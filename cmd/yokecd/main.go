package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"syscall"

	"github.com/davidmdm/x/xcontext"

	"github.com/yokecd/yoke/cmd/yokecd/internal/cmp"
	"github.com/yokecd/yoke/cmd/yokecd/internal/plugin"
	"github.com/yokecd/yoke/cmd/yokecd/internal/svr"
	"github.com/yokecd/yoke/internal"
)

func main() {
	svrMode := flag.Bool("svr", false, "run module execute server")
	cmpMode := flag.Bool("cmp", false, "serve the ArgoCD ConfigManagementPluginService directly (replaces argocd-cmp-server and -svr)")
	cmpSocket := flag.String("cmp-socket", "", "cmp mode socket path (default $ARGOCD_PLUGINSOCKFILEPATH/yokecd.sock)")

	flag.Parse()

	ctx, cancel := xcontext.WithSignalCancelation(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	ctx = internal.WithDebugFlag(ctx, func(value bool) *bool { return &value }(true))

	run := func() error {
		if *cmpMode {
			cfg := cmp.ConfigFromEnv()
			if *cmpSocket != "" {
				cfg.SocketPath = *cmpSocket
			}
			return cmp.Run(ctx, cfg)
		}
		if *svrMode {
			return svr.Run(ctx, svr.ConfigFromEnv())
		}
		cfg, err := plugin.ConfigFromEnv()
		if err != nil {
			return err
		}
		return plugin.Run(ctx, cfg)
	}

	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if !errors.Is(err, xcontext.SignalCancelError{}) {
			os.Exit(1)
		}
	}
}
