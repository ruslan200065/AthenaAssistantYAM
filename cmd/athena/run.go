package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ruslan200065/AthenaAssistantYAM/internal/daemon"
	"github.com/ruslan200065/AthenaAssistantYAM/internal/quasar"
)

func cmdRun(args []string) error {
	exe, _ := os.Executable()
	defaultData := envOr("LUNA_PLUGIN_STATE", "/data/athena")
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	var opt daemon.Options
	fs.StringVar(&opt.DataDir, "data", defaultData, "words, settings and trained models")
	fs.StringVar(&opt.Negatives, "negatives", filepath.Join(filepath.Dir(exe), "negatives.bin"), "bundled negative set")
	fs.StringVar(&opt.BundledModel, "model", envOr("ATHENA_MODEL", filepath.Join(filepath.Dir(exe), "..", "models", "athena.json")), "pre-trained wake-word model copied on first run")
	fs.StringVar(&opt.QuasarCfg, "quasar-cfg", "/system/vendor/quasar/quasar.cfg", "service ports")
	fs.StringVar(&opt.UserConfig, "user-config", quasar.UserConfigPath, "synced config with the station's name")
	fs.StringVar(&opt.Listen, "listen", ":8781", "web UI address")
	fs.BoolVar(&opt.AllowNativeAlice, "allow-native-alice", false, "allow legacy per-word Alice actions")
	fs.Parse(args)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	d, err := daemon.New(opt)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: opt.Listen, Handler: d.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	go d.Run(ctx)
	log.Printf("athena-yam: UI on %s, data in %s", opt.Listen, opt.DataDir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
