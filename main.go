package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func logf(format string, args ...any) {
	log.Printf(format, args...)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func defaultConfigPath() string {
	if v := os.Getenv("AURORA_CONFIG"); v != "" {
		return v
	}
	for _, p := range []string{"/etc/aurora/config.jsonc", "/etc/aurora/config.json"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "/etc/aurora/config.jsonc"
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: aurora [serve|renew] [-config path]")
	fmt.Fprintln(os.Stderr, "  serve   run the api and the background session renewer (default)")
	fmt.Fprintln(os.Stderr, "          first run: open /login in a browser to sign in to google once")
	fmt.Fprintln(os.Stderr, "  renew   refresh the google photos session once and exit")
}

func main() {
	cmd := "serve"
	args := os.Args[1:]
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", defaultConfigPath(), "path to the json or jsonc config file")
	fs.Usage = usage
	_ = fs.Parse(args)

	switch cmd {
	case "serve":
		serve(*cfgPath)
	case "renew":
		c, err := loadConfig(*cfgPath, false)
		if err != nil {
			log.Fatal(err)
		}
		conf = c
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := renewOnce(ctx); err != nil {
			log.Fatal(err)
		}
		logf("session saved to %s", conf.Paths.Creds)
	default:
		usage()
		os.Exit(2)
	}
}

func serve(cfgPath string) {
	c, err := loadConfig(cfgPath, true)
	if err != nil {
		log.Fatal(err)
	}
	conf = c
	initHTTP()

	a := &app{
		slots:   make(chan struct{}, conf.Limits.MaxActiveJobs),
		jobsDir: filepath.Join(conf.BaseDir, "jobs"),
		outDir:  filepath.Join(conf.BaseDir, "out"),
	}
	stateDir := filepath.Join(conf.BaseDir, "jobstate")
	for _, d := range []string{a.jobsDir, a.outDir, stateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			log.Fatal(err)
		}
	}
	a.jobs = newStore(stateDir)
	a.jobs.load(func(id string) {
		a.cleanupJobDir(id)
		_ = os.RemoveAll(filepath.Join(a.outDir, id))
	})

	runCtx, stopRun := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopRun()
	if err := ensureGotohp(runCtx); err != nil {
		logf("gotohp-cli is not ready: %v", err)
	}
	if _, err := os.Stat(conf.Paths.GotohpConfig); err != nil {
		needsLogin.Store(true)
		logf("no uploader account yet: open http://%s/login once to sign in to Google", conf.Listen)
	}
	if conf.Renew.Enabled {
		go renewLoop(runCtx)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("POST /api/auth", a.handleAuth)
	mux.HandleFunc("POST /api/mirror", a.handleMirror)
	mux.HandleFunc("POST /api/link", a.handleLink)
	mux.HandleFunc("POST /api/upload", a.handleUpload)
	mux.HandleFunc("GET /api/job/{id}", a.handleJob)
	mux.HandleFunc("GET /login", a.handleLoginPage)
	mux.HandleFunc("POST /api/login/start", a.handleLoginStart)
	mux.HandleFunc("GET /api/login/stream", a.handleLoginStream)
	mux.HandleFunc("POST /api/login/input", a.handleLoginInput)
	mux.HandleFunc("POST /api/login/stop", a.handleLoginStop)
	mux.Handle("/m/", http.StripPrefix("/m/", http.FileServer(http.Dir(a.outDir))))

	srv := &http.Server{Addr: conf.Listen, Handler: mux, ReadHeaderTimeout: secs(conf.HTTP.ReadHeaderTimeout)}
	go func() {
		logf("aurora listening on %s (config %s)", conf.Listen, cfgPath)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	<-runCtx.Done()
	ctx, cancel := context.WithTimeout(context.Background(), secs(conf.HTTP.ShutdownTimeout))
	defer cancel()
	_ = srv.Shutdown(ctx)
}
