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
)

func main() {
	socket := flag.String("socket", "", "plugin socket path (default $ARGOCD_PLUGINSOCKFILEPATH/yokecd.sock)")
	flag.Parse()

	ctx, cancel := xcontext.WithSignalCancelation(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	cfg := cmp.ConfigFromEnv()
	if *socket != "" {
		cfg.SocketPath = *socket
	}

	if err := cmp.Run(ctx, cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if !errors.Is(err, xcontext.SignalCancelError{}) {
			os.Exit(1)
		}
	}
}
