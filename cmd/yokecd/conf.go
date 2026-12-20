package main

import (
	"cmp"
	"os"
	"path/filepath"

	"github.com/davidmdm/conf"

	"github.com/yokecd/yoke/internal"
	"github.com/yokecd/yoke/internal/xcrypto"
)

type Config struct {
	SocketPath             string
	Namespace              string
	CacheFS                string
	CacheLRUCapacity       int
	ModuleAllowList        internal.Globs
	ModuleVerificationKeys xcrypto.PublicKeySet
}

func GetConfig() (cfg Config) {
	cfg.Namespace = cmp.Or(os.Getenv("ARGOCD_NAMESPACE"), "default")

	var verificationKeyPath string
	conf.Environ.Var(&cfg.CacheFS, "YOKECD_CACHE_FS", conf.Default(os.TempDir()))
	conf.Environ.Var(&cfg.CacheLRUCapacity, "YOKECD_CACHE_LRU_CAPACITY", conf.Default(8))
	conf.Environ.Var(&cfg.ModuleAllowList, "MODULE_ALLOW_LIST")
	conf.Environ.Var(&verificationKeyPath, "MODULE_VERIFICATION_KEYS_PATH")
	conf.Environ.MustParse()

	defaultSocketPath := filepath.Join(
		cmp.Or(
			os.Getenv("ARGOCD_PLUGINSOCKFILEPATH"),
			"/home/argocd/cmp-server/plugins",
		),
		"yokecd.sock",
	)

	flagParser := conf.MakeParser(conf.CommandLineArgs())
	flagParser.Var(&cfg.SocketPath, "socket", conf.Default(defaultSocketPath))
	flagParser.MustParse()

	if verificationKeyPath != "" {
		fs := conf.MakeParser(conf.MustFSFromRootPath("/"))
		fs.Var(&cfg.ModuleVerificationKeys, verificationKeyPath, conf.JSON[xcrypto.PublicKeySet], conf.Required[xcrypto.PublicKeySet](true))
		fs.MustParse()
	}

	return cfg
}
