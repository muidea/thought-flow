package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"thoughtflow/internal/pkg/appconfig"
)

func TestParseStartupFlagsAcceptsConfigDir(t *testing.T) {
	opts, err := parseStartupFlags([]string{"--config-dir", "/tmp/thoughtflow-config"})
	if err != nil {
		t.Fatalf("parseStartupFlags() error = %v", err)
	}
	if opts.ConfigDir != "/tmp/thoughtflow-config" {
		t.Fatalf("config dir = %q", opts.ConfigDir)
	}
}

func TestParseStartupFlagsReturnsFlagErrors(t *testing.T) {
	if _, err := parseStartupFlags([]string{"--unknown"}); err == nil {
		t.Fatal("expected unknown flag error")
	}
	if _, err := parseStartupFlags([]string{"--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help error = %v", err)
	}
}

func TestExecutePassesConfigDirToConfigurableLifecycle(t *testing.T) {
	lifecycle := &fakeLifecycle{}

	code := execute([]string{"--config-dir", "/tmp/thoughtflow-config"}, func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		cancel()
		return ctx, func() {}
	}, lifecycle)

	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if lifecycle.configDir != "/tmp/thoughtflow-config" {
		t.Fatalf("config dir = %q", lifecycle.configDir)
	}
}

func TestExecuteShutdownsOnInterruptAndRestoresSignalHandling(t *testing.T) {
	signalCtx, cancelSignal := context.WithCancel(context.Background())
	var stopCount atomic.Int32
	runReturned := make(chan struct{})
	shutdownStopCount := make(chan int32, 1)
	lifecycle := &fakeLifecycle{
		runFunc: func(ctx context.Context) error {
			_ = ctx
			close(runReturned)
			return nil
		},
		shutdownFunc: func(ctx context.Context) {
			_ = ctx
			shutdownStopCount <- stopCount.Load()
		},
	}

	done := make(chan int, 1)
	go func() {
		done <- execute(nil, func(parent context.Context) (context.Context, context.CancelFunc) {
			_ = parent
			return signalCtx, func() {
				stopCount.Add(1)
			}
		}, lifecycle)
	}()

	waitForClosed(t, runReturned, "run")
	cancelSignal()

	if code := waitForExitCode(t, done); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if count := lifecycle.shutdownCount.Load(); count != 1 {
		t.Fatalf("shutdown count = %d, want 1", count)
	}
	select {
	case count := <-shutdownStopCount:
		if count < 1 {
			t.Fatal("signal stop was not called before shutdown")
		}
	default:
		t.Fatal("shutdown did not record signal stop count")
	}
	if count := stopCount.Load(); count < 2 {
		t.Fatalf("signal stop count after exit = %d, want at least 2", count)
	}
}

func TestExecuteInterruptsWhileRunIsBlocking(t *testing.T) {
	signalCtx, cancelSignal := context.WithCancel(context.Background())
	runStarted := make(chan struct{})
	lifecycle := &fakeLifecycle{
		runFunc: func(ctx context.Context) error {
			close(runStarted)
			<-ctx.Done()
			return nil
		},
	}

	done := make(chan int, 1)
	go func() {
		done <- execute(nil, func(parent context.Context) (context.Context, context.CancelFunc) {
			_ = parent
			return signalCtx, func() {}
		}, lifecycle)
	}()

	waitForClosed(t, runStarted, "run")
	cancelSignal()

	if code := waitForExitCode(t, done); code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if count := lifecycle.shutdownCount.Load(); count != 1 {
		t.Fatalf("shutdown count = %d, want 1", count)
	}
}

func TestExecuteReturnsFailureWhenRunFails(t *testing.T) {
	expected := errors.New("run failed")
	lifecycle := &fakeLifecycle{runErr: expected}

	code := execute(nil, func(parent context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(parent)
	}, lifecycle)

	if code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	if count := lifecycle.shutdownCount.Load(); count != 1 {
		t.Fatalf("shutdown count = %d, want 1", count)
	}
}

type fakeLifecycle struct {
	startupErr   error
	runErr       error
	runFunc      func(context.Context) error
	shutdownFunc func(context.Context)
	configDir    string

	startupCount  atomic.Int32
	runCount      atomic.Int32
	shutdownCount atomic.Int32
}

func (f *fakeLifecycle) SetConfigDir(configDir string) {
	f.configDir = configDir
}

func (f *fakeLifecycle) Startup(ctx context.Context) error {
	_ = ctx
	f.startupCount.Add(1)
	return f.startupErr
}

func (f *fakeLifecycle) Run(ctx context.Context) error {
	f.runCount.Add(1)
	if f.runFunc != nil {
		return f.runFunc(ctx)
	}
	return f.runErr
}

func (f *fakeLifecycle) Shutdown(ctx context.Context) {
	f.shutdownCount.Add(1)
	if f.shutdownFunc != nil {
		f.shutdownFunc(ctx)
	}
}

func waitForClosed(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatalf("%s did not complete", name)
	}
}

func waitForExitCode(t *testing.T, done <-chan int) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(time.Second):
		t.Fatal("execute did not return")
		return -1
	}
}

func TestExecuteHealthcheckSubcommand(t *testing.T) {
	var statusCode atomic.Int32
	statusCode.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(statusCode.Load()))
	}))
	defer srv.Close()

	if code := execute([]string{"healthcheck", "--url", srv.URL}, nil, nil); code != 0 {
		t.Fatalf("healthy exit code = %d, want 0", code)
	}

	statusCode.Store(http.StatusServiceUnavailable)
	if code := execute([]string{"healthcheck", "--url", srv.URL}, nil, nil); code != 1 {
		t.Fatalf("unhealthy exit code = %d, want 1", code)
	}
}

func TestRunHealthcheckValidationAndErrors(t *testing.T) {
	if code := runHealthcheck([]string{"--help"}, nil); code != 0 {
		t.Fatalf("help exit code = %d, want 0", code)
	}
	if code := runHealthcheck([]string{"--unknown"}, nil); code != 2 {
		t.Fatalf("unknown flag exit code = %d, want 2", code)
	}
	if code := runHealthcheck([]string{"extra-arg"}, nil); code != 2 {
		t.Fatalf("extra arg exit code = %d, want 2", code)
	}
	if code := runHealthcheck([]string{"--timeout", "0s"}, nil); code != 2 {
		t.Fatalf("zero timeout exit code = %d, want 2", code)
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowSrv.Close()

	if code := runHealthcheck([]string{"--url", slowSrv.URL, "--timeout", "10ms"}, slowSrv.Client()); code != 1 {
		t.Fatalf("timeout exit code = %d, want 1", code)
	}

	unreachableSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	unreachableURL := unreachableSrv.URL
	unreachableSrv.Close()

	if code := runHealthcheck([]string{"--url", unreachableURL, "--timeout", "100ms"}, nil); code != 1 {
		t.Fatalf("unreachable exit code = %d, want 1", code)
	}

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL, http.StatusFound)
	}))
	defer redirectSrv.Close()

	if code := runHealthcheck([]string{"--url", redirectSrv.URL}, nil); code != 1 {
		t.Fatalf("redirect exit code = %d, want 1", code)
	}
}

func TestResolveHealthcheckURL(t *testing.T) {
	t.Cleanup(appconfig.ResetForTesting)

	if got := resolveHealthcheckURL("  http://127.0.0.1:9999/health/ready  ", ""); got != "http://127.0.0.1:9999/health/ready" {
		t.Fatalf("explicit url = %q", got)
	}

	cases := []struct {
		name string
		toml string
		want string
	}{
		{
			name: "wildcard ipv4 maps to loopback",
			toml: "[server]\nhost = \"0.0.0.0\"\nport = 8080\n",
			want: "http://127.0.0.1:8080/health/ready",
		},
		{
			name: "wildcard ipv6 maps to loopback",
			toml: "[server]\nhost = \"::\"\nport = 9090\n",
			want: "http://127.0.0.1:9090/health/ready",
		},
		{
			name: "empty host falls back to loopback",
			toml: "[server]\nhost = \"\"\nport = 7070\n",
			want: "http://127.0.0.1:7070/health/ready",
		},
		{
			name: "custom host and port preserved",
			toml: "[server]\nhost = \"127.0.0.2\"\nport = 8181\n",
			want: "http://127.0.0.2:8181/health/ready",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			appconfig.ResetForTesting()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "application.toml"), []byte(tc.toml), 0o600); err != nil {
				t.Fatalf("write application.toml: %v", err)
			}
			if got := resolveHealthcheckURL("", dir); got != tc.want {
				t.Fatalf("resolveHealthcheckURL() = %q, want %q", got, tc.want)
			}
		})
	}
}
