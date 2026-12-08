package ctrl

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/davidmdm/x/xerr"
	"github.com/davidmdm/x/xruntime"
	"github.com/davidmdm/x/xsync"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/dynamicinformer"
	kcache "k8s.io/client-go/tools/cache"

	"github.com/yokecd/yoke/internal"
	internalk8s "github.com/yokecd/yoke/internal/k8s"
	"github.com/yokecd/yoke/pkg/k8s"
)

type (
	eventMeta struct {
		attempts int
	}
	Event struct {
		Name      string
		Namespace string
		schema.GroupKind

		meta eventMeta
	}
)

func (evt Event) WithoutMeta() Event {
	return Event{
		Name:      evt.Name,
		Namespace: evt.Namespace,
		GroupKind: evt.GroupKind,
	}
}

type Result struct {
	Requeue      bool
	RequeueAfter time.Duration
}

func (evt Event) String() string {
	return fmt.Sprintf("%s/%s:%s", evt.Namespace, evt.GroupKind, evt.Name)
}

type HandleFunc func(context.Context, Event) (Result, error)

type gkstate struct {
	handler  HandleFunc
	lister   kcache.GenericLister
	filter   func(Event) bool
	factory  dynamicinformer.DynamicSharedInformerFactory
	shutdown func()
}

type Instance struct {
	events *Queue[Event]
	gks    xsync.Map[schema.GroupKind, gkstate]
	Params
}

type Funcs struct {
	Handler  HandleFunc
	Teardown func()
}

type Params struct {
	Client      *k8s.Client
	Logger      *slog.Logger
	Concurrency int
}

func NewController(params Params) *Instance {
	params.Concurrency = max(params.Concurrency, 1)
	return &Instance{
		Params: params,
		events: NewQueue[Event](params.Concurrency),
		gks:    xsync.Map[schema.GroupKind, gkstate]{},
	}
}

type Entry struct {
	Funcs
	GroupKind  schema.GroupKind
	Filter     func(event Event) bool
	Forwarders []schema.GroupKind
	SyncCache  bool
}

func (instance *Instance) Register(ctx context.Context, entries ...Entry) error {
	var errs []error
	for _, entry := range entries {
		if err := instance.register(ctx, entry); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", entry.GroupKind, err))
		}
	}
	return xerr.JoinOrdered(errs...)
}

func (instance *Instance) register(ctx context.Context, entry Entry) error {
	instance.Client.Mapper.Reset()

	mapping, err := instance.Client.Mapper.RESTMapping(entry.GroupKind)
	if err != nil {
		return fmt.Errorf("failed to get rest mapping: %w", err)
	}

	factory := dynamicinformer.NewDynamicSharedInformerFactory(instance.Client.Dynamic, 0)

	genericInformer := factory.ForResource(mapping.Resource)
	informer := genericInformer.Informer()
	lister := genericInformer.Lister()

	var resourceMap xsync.Set[Event]

	informerHandler := func(op func(Event)) func(obj any) {
		return func(obj any) {
			resource := obj.(*unstructured.Unstructured)
			event := Event{
				Name:      resource.GetName(),
				Namespace: resource.GetNamespace(),
				GroupKind: entry.GroupKind,
			}
			if mapping.Scope == meta.RESTScopeNamespace && event.Namespace == "" {
				event.Namespace = "default"
			}
			instance.events.Enqueue(event)
			op(event)
		}
	}

	informerUpdateHandler := func(oldObj any, newObj any) {
		prev := oldObj.(*unstructured.Unstructured)
		next := newObj.(*unstructured.Unstructured)
		if internal.ResourcesAreEqual(prev, next) {
			return
		}
		event := Event{
			Name:      next.GetName(),
			Namespace: next.GetNamespace(),
			GroupKind: entry.GroupKind,
		}
		if mapping.Scope == meta.RESTScopeNamespace && event.Namespace == "" {
			event.Namespace = "default"
		}
		instance.events.Enqueue(event)
		resourceMap.Add(event)
	}

	eventHandlers := kcache.ResourceEventHandlerFuncs{
		AddFunc:    informerHandler(resourceMap.Add),
		DeleteFunc: informerHandler(resourceMap.Del),
		UpdateFunc: informerUpdateHandler,
	}

	if _, err := informer.AddEventHandler(eventHandlers); err != nil {
		return fmt.Errorf("failed to add event handlers: %w", err)
	}

	for _, forward := range entry.Forwarders {
		mapping, err := instance.Client.Mapper.RESTMapping(forward)
		if err != nil {
			return fmt.Errorf("failed to get rest mapping: %w", err)
		}

		requeue := func(obj any) {
			resource := obj.(*unstructured.Unstructured)
			evt := Event{
				Name:      resource.GetName(),
				Namespace: resource.GetNamespace(),
				GroupKind: entry.GroupKind,
			}
			if resourceMap.Has(evt) {
				instance.events.Enqueue(evt)
			}
		}

		if _, err := factory.ForResource(mapping.Resource).Informer().AddEventHandler(kcache.ResourceEventHandlerFuncs{
			AddFunc:    requeue,
			UpdateFunc: func(_ any, obj any) { requeue(obj) },
			DeleteFunc: requeue,
		}); err != nil {
			return fmt.Errorf("failed to add event handlers for forwarder: %s: %w", forward, err)
		}
	}

	ctx, cancel := context.WithCancel(ctx)

	factory.Start(ctx.Done())
	if entry.SyncCache {
		factory.WaitForCacheSync(ctx.Done())
		for gk, synced := range factory.WaitForCacheSync(ctx.Done()) {
			if logger := instance.Logger; logger != nil {
				logger.Info("finished syncing cache", "groupResource", gk.GroupResource().String(), "synced", synced)
			}
		}
	}

	if err := context.Cause(ctx); err != nil {
		cancel()
		return err
	}

	instance.gks.Store(
		entry.GroupKind,
		gkstate{
			factory: factory,
			handler: entry.Handler,
			shutdown: sync.OnceFunc(func() {
				cancel()
				factory.Shutdown()
				instance.gks.Delete(entry.GroupKind)
				if teardown := entry.Teardown; teardown != nil {
					teardown()
				}
			}),
			lister: lister,
			filter: entry.Filter,
		},
	)

	return nil
}

func (instance *Instance) SyncAllCache(ctx context.Context) error {
	var wg sync.WaitGroup
	for state := range instance.gks.Values() {
		wg.Go(func() {
			for gk, synced := range state.factory.WaitForCacheSync(ctx.Done()) {
				if logger := instance.Logger; logger != nil {
					logger.Info("finished syncing cache", "groupResource", gk.GroupResource().String(), "synced", synced)
				}
			}
		})
	}
	wg.Wait()
	return context.Cause(ctx)
}

func (instance *Instance) ShutdownGK(gk schema.GroupKind) {
	state, ok := instance.gks.Load(gk)
	if !ok {
		return
	}
	state.shutdown()
}

func (instance *Instance) Run(ctx context.Context) error {
	ctx = context.WithValue(ctx, loggerKey{}, instance.Logger)
	ctx = context.WithValue(ctx, rootLoggerKey{}, instance.Logger)

	defer instance.events.Stop()

	var (
		wg     sync.WaitGroup
		active xsync.Map[string, *atomic.Uint32]
		timers xsync.Map[string, *time.Timer]
	)

	for range instance.Concurrency {
		wg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case event := <-instance.events.Pull():
					func() {
						defer func() {
							if e := recover(); e != nil {
								Logger(ctx).Error("Caught Control Loop Panic", "error", e, "stack", xruntime.CallStack(-1))
							}
						}()

						state, ok := instance.gks.Load(event.GroupKind)
						if !ok {
							Logger(ctx).Warn("event received but not handler registered for groupkind", "gk", event.GroupKind)
							return
						}

						if state.filter != nil && !state.filter(event) {
							return
						}

						count, _ := active.LoadOrStore(event.String(), new(atomic.Uint32))
						if count := count.Add(1); count > 1 {
							return
						}
						defer func() {
							active.Delete(event.String())
							if count.Load() > 1 {
								instance.events.Enqueue(event)
							}
						}()

						if timer, loaded := timers.LoadAndDelete(event.String()); loaded {
							timer.Stop()
						}

						start := time.Now()

						logger := Logger(ctx).With(
							slog.String("loopId", randHex()),
							slog.String("startTime", start.Format("2006-01-02T15:04:05.999Z07:00")),
							slog.Group(
								"event",
								"name", event.Name,
								"namespace", event.Namespace,
								"groupKind", event.GroupKind,
								"attempt", event.meta.attempts+1,
							),
						)

						// It is important that we do not cancel the handler mid-execution.
						// Rather we only exit once the loop is idle.
						ctx := context.WithoutCancel(ctx)
						ctx = context.WithValue(ctx, loggerKey{}, logger)
						ctx = context.WithValue(ctx, clientKey{}, instance.Client)
						ctx = context.WithValue(ctx, instanceKey{}, instance)
						ctx = internal.WithStdio(ctx, io.Discard, io.Discard, internal.Stdin(ctx))

						result, err := safe(state.handler)(ctx, event)

						shouldRequeue := result.Requeue || result.RequeueAfter > 0 || (err != nil && !errors.Is(err, terminalError{}))

						if shouldRequeue {
							if result.RequeueAfter == 0 {
								result.RequeueAfter = withJitter(min(time.Duration(powInt(2, event.meta.attempts))*time.Second, 15*time.Minute), 0.10)
							}
							logger = logger.With(slog.String("requeueAfter", result.RequeueAfter.String()))
							timers.Store(event.String(), time.AfterFunc(result.RequeueAfter, func() {
								if err != nil {
									event.meta.attempts++
								} else {
									event.meta.attempts = 0
								}
								timers.Delete(event.String())
								instance.events.Enqueue(event)
							}))
						}

						logger = logger.With("elapsed", time.Since(start).Round(time.Millisecond).String())

						if err != nil {
							logger.Error("error processing event", slog.String("error", err.Error()))
							return
						}
						logger.Info("reconcile successfull")
					}()
				}
			}
		})
	}

	wg.Wait()

	return context.Cause(ctx)
}

func (instance *Instance) IsListeningForGK(gk schema.GroupKind) bool {
	_, ok := instance.gks.Load(gk)
	return ok
}

func (instance *Instance) SendEvent(evt Event) {
	instance.events.Enqueue(evt)
}

func powInt(base int, up int) int {
	result := 1
	for range up {
		result *= base
	}
	return result
}

func randHex() string {
	data := make([]byte, 4)
	for i := range len(data) {
		data[i] = byte(rand.UintN(256))
	}
	return hex.EncodeToString(data)
}

var discardLogger = slog.New(slog.DiscardHandler)

type loggerKey struct{}

func Logger(ctx context.Context) *slog.Logger {
	if logger, _ := ctx.Value(loggerKey{}).(*slog.Logger); logger != nil {
		return logger
	}
	return discardLogger
}

// AddLoggingAttributes modifies contextual logger by updating it with given attributes.
// Attributes are passed directlt the (slog.Logger).With() method.
func AddLoggingAttributes(ctx context.Context, attrs ...any) {
	if logger := Logger(ctx); logger != nil {
		*logger = *logger.With(attrs...)
	}
}

type rootLoggerKey struct{}

func RootLogger(ctx context.Context) *slog.Logger {
	if logger, _ := ctx.Value(rootLoggerKey{}).(*slog.Logger); logger != nil {
		return logger
	}
	return discardLogger
}

type clientKey struct{}

func Client(ctx context.Context) *k8s.Client {
	client, _ := ctx.Value(clientKey{}).(*k8s.Client)
	return client
}

type instanceKey struct{}

func Inst(ctx context.Context) *Instance {
	instance, _ := ctx.Value(instanceKey{}).(*Instance)
	return instance
}

func withJitter(duration time.Duration, percent float64) time.Duration {
	offset := float64(duration) * percent
	jitter := 2 * offset * rand.Float64()
	return time.Duration(float64(duration) - offset + jitter).Round(time.Second)
}

func safe(handler HandleFunc) HandleFunc {
	return func(ctx context.Context, event Event) (result Result, err error) {
		defer func() {
			if e := recover(); e != nil {
				err = xerr.Join(err, fmt.Errorf("%v", e))
				Logger(ctx).Error("Caught Panic", "error", err, "stack", xruntime.CallStack(-1).String())
			}
		}()
		return handler(ctx, event)
	}
}

type ResourceCache[T any] struct {
	lister kcache.GenericNamespaceLister
	filter func(Event) bool
}

func (r ResourceCache[T]) Get(name string) (*T, error) {
	obj, err := r.lister.Get(name)
	if err != nil {
		return nil, err
	}
	raw := obj.(*unstructured.Unstructured)
	if r.filter != nil && !r.filter(Event{Name: raw.GetName(), Namespace: raw.GetNamespace()}) {
		gvk := raw.GetObjectKind().GroupVersionKind()
		return nil, kerrors.NewNotFound(schema.GroupResource{Group: gvk.Group, Resource: gvk.Kind}, raw.GetName())
	}
	var result T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (r ResourceCache[T]) List(selector labels.Selector) ([]*T, error) {
	objects, err := r.lister.List(selector)
	if err != nil {
		return nil, err
	}
	result := make([]*T, 0, len(objects))
	for _, item := range objects {
		raw := item.(*unstructured.Unstructured)
		if r.filter != nil && !r.filter(Event{Name: raw.GetName(), Namespace: raw.GetNamespace()}) {
			continue
		}
		var value T
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &value); err != nil {
			return nil, err
		}
		result = append(result, &value)
	}
	return result, nil
}

func Cache[T any, obj internalk8s.MetaObject[T]](ctx context.Context, gk schema.GroupKind, ns string) *ResourceCache[T] {
	state, loaded := Inst(ctx).gks.Load(gk)
	if !loaded {
		return nil
	}
	return &ResourceCache[T]{
		lister: func() kcache.GenericNamespaceLister {
			if ns != "" {
				return state.lister.ByNamespace(ns)
			}
			return state.lister
		}(),
		filter: state.filter,
	}
}

func CacheFromEvent[T any, obj internalk8s.MetaObject[T]](ctx context.Context, evt Event) *ResourceCache[T] {
	return Cache[T, obj](ctx, evt.GroupKind, evt.Namespace)
}

type terminalError struct {
	internal error
}

func (err terminalError) Error() string {
	return err.internal.Error()
}

func (err terminalError) Unwrap() error {
	return err.internal
}

func (terminalError) Is(err error) bool {
	_, ok := err.(terminalError)
	return ok
}

// Terminal marks an error as terminal.
// The controller will consider this error as non-retryable and will not requeue the event.
// ctrl.Result Requeue / RequeueAfter takes precedence.
func Terminal(err error) error {
	return terminalError{err}
}

// Terminalf is a convenience wrapper to build a terminal error using fmt.Errorf.
func Terminalf(format string, args ...any) error {
	return Terminal(fmt.Errorf(format, args...))
}
