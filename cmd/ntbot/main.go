// Command ntbot is a single binary bridge between Nextcloud Talk bots and any
// OpenAI- or Anthropic-compatible LLM API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/hanyixuanten/talk-ai-bridge/internal/bot"
	"github.com/hanyixuanten/talk-ai-bridge/internal/config"
	"github.com/hanyixuanten/talk-ai-bridge/internal/llm"
	"github.com/hanyixuanten/talk-ai-bridge/internal/talk"
)

// version is injected at build time:
//
//	go build -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, "ntbot:", err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string) error {
	command := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}

	switch command {
	case "serve":
		return serve(args, getenv)
	case "check":
		return check(args, getenv)
	case "ping":
		return ping(args, getenv)
	case "install":
		return install(args)
	case "version":
		fmt.Printf("ntbot %s (%s %s/%s)\n", version, runtime.Version(), runtime.GOOS, runtime.GOARCH)
		return nil
	case "help", "-h", "--help":
		usage(os.Stdout)
		return nil
	default:
		usage(os.Stderr)
		return fmt.Errorf("unknown command %q", command)
	}
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `ntbot %s - Nextcloud Talk to LLM bridge

Usage:
  ntbot [serve] [flags]    run the webhook server (default command)
  ntbot check [flags]      validate the configuration and print it
  ntbot ping  [flags]      send a test prompt to the configured model
  ntbot install [flags]    print the occ talk:bot:install command to run
  ntbot version            print the build version

Every flag has an environment variable counterpart, see README.md.
The bot secret must be the one passed to occ talk:bot:install (40-128 chars).
`, version)
}

func newLogger(cfg *config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, opts))
}

func serve(args []string, getenv func(string) string) error {
	cfg, err := config.Load(args, getenv)
	if err != nil {
		return err
	}
	logger := newLogger(cfg)

	model, err := llm.New(llm.Config{
		Provider: cfg.Provider,
		Model:    cfg.Model,
		APIKey:   cfg.APIKey,
		BaseURL:  cfg.BaseURL,
		Timeout:  cfg.Timeout,
	})
	if err != nil {
		return err
	}

	srv := bot.New(cfg, model, talk.NewClient(cfg.TalkBaseURL, cfg.Secret), logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go srv.Start(ctx)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening",
			"addr", cfg.Listen,
			"provider", cfg.Provider,
			"model", cfg.Model,
			"trigger", cfg.Trigger,
			"bot_name", cfg.BotName,
			"bot_id", cfg.BotID,
			"version", version)
		if cfg.Trigger == config.TriggerMention && cfg.BotName == "" && cfg.BotID == "" {
			logger.Warn("mention trigger without a bot name: every bot mention will be answered. " +
				"Set NC_TALK_BOT_NAME to the name registered with occ talk:bot:install for exact matching")
		}
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		logger.Info("shutdown requested")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Warn("graceful shutdown failed", "error", err)
		}
		return nil
	}
}

func check(args []string, getenv func(string) string) error {
	cfg, err := config.Load(args, getenv)
	if err != nil {
		return fmt.Errorf("configuration is invalid: %w", err)
	}
	fmt.Println("configuration is valid")
	fmt.Println("")
	fmt.Print(cfg.Redacted().String())
	return nil
}

func ping(args []string, getenv func(string) string) error {
	fs := flag.NewFlagSet("ping", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	prompt := fs.String("prompt", "Reply with the single word: pong", "test prompt")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(fs.Args(), getenv)
	if err != nil {
		return err
	}
	model, err := llm.New(llm.Config{
		Provider: cfg.Provider,
		Model:    cfg.Model,
		APIKey:   cfg.APIKey,
		BaseURL:  cfg.BaseURL,
		Timeout:  cfg.Timeout,
	})
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	start := time.Now()
	reply, err := model.Chat(ctx, llm.Request{
		System:      "You are a connectivity check. Answer as briefly as possible.",
		Messages:    []llm.Message{{Role: llm.RoleUser, Content: *prompt}},
		Temperature: 0,
		MaxTokens:   64,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", model.Name(), err)
	}
	fmt.Printf("%s answered in %s: %s\n", model.Name(), time.Since(start).Round(time.Millisecond), reply.Text)
	if reply.Usage.TotalTokens > 0 {
		fmt.Printf("tokens: %d prompt / %d completion\n", reply.Usage.PromptTokens, reply.Usage.CompletionTokens)
	}
	return nil
}

func install(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	url := fs.String("url", "", "public URL of this bridge, including the webhook path")
	name := fs.String("name", "AI", "bot display name registered in Talk")
	secret := fs.String("secret", "", "shared secret (40-128 chars); generate one with: openssl rand -hex 32")
	path := fs.String("path", "/webhook", "webhook path appended to -url when -url has none")
	features := fs.String("features", "webhook,response", "comma separated Talk bot features")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *url == "" {
		return errors.New("install: -url is required, e.g. -url https://bridge.example.com")
	}
	if *secret == "" {
		return errors.New("install: -secret is required (40-128 characters)")
	}
	if len(*secret) < 40 || len(*secret) > 128 {
		return fmt.Errorf("install: secret must be 40-128 characters, got %d", len(*secret))
	}

	webhook := strings.TrimRight(*url, "/")
	if !strings.HasSuffix(webhook, *path) && !strings.Contains(strings.TrimPrefix(webhook, "https://"), "/webhook") {
		webhook += *path
	}

	var flags []string
	for _, feature := range strings.Split(*features, ",") {
		feature = strings.TrimSpace(feature)
		if feature == "" {
			continue
		}
		flags = append(flags, "--feature "+feature)
	}

	fmt.Println("Run this on the Nextcloud server, as the web server user:")
	fmt.Println("")
	fmt.Printf("./occ talk:bot:install %s \\\n  --name %q \\\n  %q %q\n",
		strings.Join(flags, " "), *name, *secret, webhook)
	fmt.Println("")
	fmt.Println("Then enable the bot in a conversation:")
	fmt.Println("  Conversation settings -> Bots -> add the bot")
	fmt.Println("")
	fmt.Println("Keep the secret identical to NC_TALK_BOT_SECRET of this bridge.")
	return nil
}
