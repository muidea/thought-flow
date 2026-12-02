package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"thoughtflow/internal/pkg/appconfig"
)

const defaultHealthcheckTimeout = 3 * time.Second

func runHealthcheck(args []string, client *http.Client) int {
	flags := flag.NewFlagSet("thoughtflow healthcheck", flag.ContinueOnError)
	configDir := flags.String("config-dir", appconfig.ConfigDir(), "config directory containing application.toml")
	rawURL := flags.String("url", "", "health endpoint URL override")
	timeout := flags.Duration("timeout", defaultHealthcheckTimeout, "healthcheck request timeout")

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		slog.Error("parse healthcheck flags failed", "error", err)
		return 2
	}
	if flags.NArg() > 0 {
		slog.Error("unexpected healthcheck arguments", "args", flags.Args())
		return 2
	}
	if *timeout <= 0 {
		slog.Error("healthcheck timeout must be positive", "timeout", *timeout)
		return 2
	}

	targetURL := resolveHealthcheckURL(*rawURL, *configDir)
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	if err := probeHealthcheck(ctx, client, targetURL); err != nil {
		slog.Error("healthcheck failed", "url", targetURL, "error", err)
		return 1
	}
	return 0
}

func resolveHealthcheckURL(rawURL, configDir string) string {
	if trimmed := strings.TrimSpace(rawURL); trimmed != "" {
		return trimmed
	}
	if strings.TrimSpace(configDir) == "" {
		configDir = appconfig.ConfigDir()
	}
	cfg := appconfig.LoadWithConfigDir(configDir)
	host := strings.TrimSpace(cfg.Server.Host)
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	port := strings.TrimSpace(cfg.Server.Port)
	if port == "" {
		port = "8080"
	}
	return "http://" + net.JoinHostPort(host, port) + "/health/ready"
}

func probeHealthcheck(ctx context.Context, client *http.Client, targetURL string) error {
	if client == nil {
		client = &http.Client{
			Transport: &http.Transport{Proxy: nil},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}
	return nil
}
