// Command relay-manager is the RustDesk Relay Manager: an independent scheduling plugin
// for official RustDesk Server OSS hbbs. It never carries remote desktop traffic.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/rustdesk-relay-manager/manager/internal/api"
	"github.com/rustdesk-relay-manager/manager/internal/app"
	"github.com/rustdesk-relay-manager/manager/internal/auth"
	"github.com/rustdesk-relay-manager/manager/internal/config"
	"github.com/rustdesk-relay-manager/manager/internal/logging"
	"github.com/rustdesk-relay-manager/manager/internal/version"
	"github.com/rustdesk-relay-manager/manager/internal/web"
)

func main() {
	var (
		configPath  = flag.String("config", "config/config.yaml", "path to the YAML configuration file")
		showVersion = flag.Bool("version", false, "print version and exit")
		checkConfig = flag.Bool("check-config", false, "validate the configuration file and exit")
		hashPw      = flag.Bool("hash-password", false, "read a password from stdin and print its bcrypt hash")
		printHook   = flag.Bool("print-hook-env", false, "print RRM_HOOK_* environment variables derived from config and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Printf("relay-manager %s (commit %s, built %s, api v%s)\n", version.Version, version.Commit, version.BuildTime, version.APIVersion)
		return
	}
	if *hashPw {
		pw, err := readLine()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		hash, err := auth.HashPassword(pw)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		fmt.Println(hash)
		return
	}

	store := config.NewStore(*configPath)
	if *checkConfig {
		if err := store.Load(); err != nil {
			fmt.Fprintln(os.Stderr, "configuration invalid:", err)
			os.Exit(1)
		}
		c := store.Current()
		fmt.Printf("configuration OK: %d node(s), revision %s\n", len(c.Nodes), store.Revision()[:12])
		return
	}
	if *printHook {
		if err := store.Load(); err != nil {
			fmt.Fprintln(os.Stderr, "configuration invalid:", err)
			os.Exit(1)
		}
		c := store.Current()
		fmt.Printf("RRM_HOOK_ENABLED=1\n")
		fmt.Printf("RRM_HOOK_ENDPOINT=http://%s\n", c.Server.Listen)
		fmt.Printf("RRM_HOOK_TIMEOUT_MS=%d\n", c.Hook.TimeoutMs)
		fmt.Printf("RRM_HOOK_MAX_TIMEOUT_MS=%d\n", c.Hook.MaxTimeoutMs)
		return
	}

	if err := store.Load(); err != nil {
		fmt.Fprintln(os.Stderr, "failed to load configuration:", err)
		fmt.Fprintln(os.Stderr, "hint: copy config/config.example.yaml to the configured path or run ./manage.sh install")
		os.Exit(1)
	}
	cfg := store.Current()
	logger := logging.New(app.LoggingOptions(cfg))
	defer logger.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	application, err := app.New(ctx, store, logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, "startup failed:", err)
		os.Exit(1)
	}
	defer application.Stop()

	if pw := application.BootstrapPassword(); pw != "" {
		logger.Warn("auth", "generated initial admin password (store it now; only its hash is persisted)", "username", "admin", "password", pw)
		fmt.Fprintf(os.Stderr, "\n============================================================\n 首次启动已生成管理员密码: %s\n 请立即保存；此密码仅显示一次，之后只保存 bcrypt 哈希。\n============================================================\n\n", pw)
	}

	// SIGHUP triggers a manual config reload in addition to the file watcher.
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hupCh:
				if err := application.ReloadConfig(); err != nil {
					logger.Warn("config", "manual reload failed; previous configuration remains active", "error", err.Error())
				} else {
					logger.Info("config", "manual reload succeeded", "revision", store.Revision())
				}
			}
		}
	}()

	srv := api.New(application, web.FS())
	if !cfg.Server.Enabled {
		logger.Warn("api", "server.enabled=false: HTTP API is disabled; waiting for signal", "listen", cfg.Server.Listen)
		<-ctx.Done()
		return
	}
	logger.Info("api", "HTTP API listening", "listen", cfg.Server.Listen, "hook_token_required", application.HookToken() != "")
	if err := srv.ListenAndServe(ctx, cfg.Server.Listen); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		logger.Error("api", "HTTP server stopped with error", "error", err.Error())
		application.Stop()
		os.Exit(1)
	}
}

func readLine() (string, error) {
	rd := bufio.NewReader(os.Stdin)
	line, err := rd.ReadString('\n')
	line = strings.TrimRight(line, "\r\n")
	if err != nil && line == "" {
		return "", err
	}
	return line, nil
}
