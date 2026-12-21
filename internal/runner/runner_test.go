package runner

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
	"github.com/AndreyOkh/ros-fleet/internal/notifier"
	"github.com/AndreyOkh/ros-fleet/internal/state"
	"github.com/AndreyOkh/ros-fleet/internal/zabbix"
)

func TestRunnerContextCancellation(t *testing.T) {
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	statePath := filepath.Join(tempDir, "state.json")

	cfgJSON := `{
		"backup_dir": "` + tempDir + `",
		"state_file": "` + statePath + `",
		"concurrency": 2,
		"timeout_sec": 5,
		"defaults": {
			"port": 22,
			"user": "admin",
			"password": "pwd"
		},
		"routers": [
			{"name": "R1", "host": "127.0.0.1"},
			{"name": "R2", "host": "127.0.0.2"}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	stateMgr, err := state.NewManager(statePath, slog.Default())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	r := New(cfgMgr, stateMgr, slog.Default())
	summary, err := r.Run(ctx)
	if err != nil {
		t.Fatalf("unexpected fatal error: %v", err)
	}

	if summary.TotalRouters != 2 {
		t.Errorf("TotalRouters = %d, want 2", summary.TotalRouters)
	}
	if summary.FailedCount != 2 {
		t.Errorf("FailedCount = %d, want 2", summary.FailedCount)
	}
}

func newTestRunner(t *testing.T, retryJSON string, extraRouters string) (*Runner, *config.Manager) {
	t.Helper()
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	statePath := filepath.Join(tempDir, "state.json")

	routersJSON := `{"name": "R1", "host": "127.0.0.1"}`
	if extraRouters != "" {
		routersJSON = extraRouters
	}

	retryField := ""
	if retryJSON != "" {
		retryField = `"retry": ` + retryJSON + `,`
	}

	cfgJSON := fmt.Sprintf(`{
		"config_version": 3,
		"binary_backup_dir": %q,
		"export_dir": %q,
		"state_file": %q,
		"concurrency": 2,
		"timeout_sec": 5,
		%s
		"defaults": {
			"port": 22,
			"user": "admin",
			"password": "pwd"
		},
		"routers": [%s]
	}`, filepath.Join(tempDir, "bin"), filepath.Join(tempDir, "exp"), statePath, retryField, routersJSON)

	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	stateMgr, err := state.NewManager(statePath, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfgMgr, stateMgr, slog.Default())
	r.retryIntervalOverride = 20 * time.Millisecond
	return r, cfgMgr
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", timeout)
}

func TestRetrySucceedsOnSecondAttempt(t *testing.T) {
	r, _ := newTestRunner(t, `{"max_attempts": 5, "interval_minutes": 60}`, "")

	var calls atomic.Int32
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		n := calls.Add(1)
		if n < 3 {
			return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: false, Err: errors.New("ssh dial failed")}
		}
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: true}
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.StartRetryLoop(loopCtx)
	}()

	summary, err := r.Run(loopCtx)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if summary.FailedCount != 1 {
		t.Fatalf("initial FailedCount = %d, want 1", summary.FailedCount)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return calls.Load() == 3 && r.PendingRetries() == 0
	})

	time.Sleep(60 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Errorf("total calls = %d, want 3 (1 initial + 2 retries)", got)
	}

	cancel()
	<-done
}

func TestRetryExhaustedAfterMaxAttempts(t *testing.T) {
	r, _ := newTestRunner(t, `{"max_attempts": 3, "interval_minutes": 60}`, "")

	var calls atomic.Int32
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		calls.Add(1)
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: false, Err: errors.New("unreachable")}
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.StartRetryLoop(loopCtx)
	}()

	if _, err := r.Run(loopCtx); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return calls.Load() == 4 && r.PendingRetries() == 0
	})

	time.Sleep(60 * time.Millisecond)
	if got := calls.Load(); got != 4 {
		t.Errorf("total calls = %d, want 4 (1 initial + 3 retries)", got)
	}

	cancel()
	<-done
}

func TestRetryDisabledWhenMaxAttemptsZero(t *testing.T) {
	r, _ := newTestRunner(t, `{"max_attempts": 0, "interval_minutes": 60}`, "")

	var calls atomic.Int32
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		calls.Add(1)
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: false, Err: errors.New("unreachable")}
	}

	if _, err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if r.PendingRetries() != 0 {
		t.Errorf("PendingRetries = %d, want 0", r.PendingRetries())
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

func TestRetryClearedOnRunSingleSuccess(t *testing.T) {
	r, _ := newTestRunner(t, `{"max_attempts": 5, "interval_minutes": 60}`, "")
	r.retryIntervalOverride = 5 * time.Second // long enough not to fire before RunSingle

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		if shouldFail.Load() {
			return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: false, Err: errors.New("down")}
		}
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: true}
	}

	if _, err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if r.PendingRetries() != 1 {
		t.Fatalf("PendingRetries = %d, want 1", r.PendingRetries())
	}

	shouldFail.Store(false)
	rep, err := r.RunSingle(context.Background(), "R1")
	if err != nil || !rep.Success {
		t.Fatalf("RunSingle failed: rep=%+v err=%v", rep, err)
	}
	if r.PendingRetries() != 0 {
		t.Errorf("PendingRetries after RunSingle success = %d, want 0", r.PendingRetries())
	}
}

func TestRetrySkipsDisabledRouter(t *testing.T) {
	r, cfgMgr := newTestRunner(t, `{"max_attempts": 5, "interval_minutes": 60}`, "")
	r.retryIntervalOverride = 40 * time.Millisecond

	var calls atomic.Int32
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		calls.Add(1)
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: false, Err: errors.New("down")}
	}

	if _, err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if r.PendingRetries() != 1 {
		t.Fatalf("PendingRetries = %d, want 1", r.PendingRetries())
	}

	enabled, err := cfgMgr.ToggleRouter("R1")
	if err != nil {
		t.Fatalf("ToggleRouter failed: %v", err)
	}
	if enabled {
		t.Fatalf("expected R1 to be disabled")
	}

	loopCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.StartRetryLoop(loopCtx)
	}()

	waitUntil(t, 2*time.Second, func() bool {
		return r.PendingRetries() == 0
	})
	if got := calls.Load(); got != 1 {
		t.Errorf("calls = %d, want 1 (disabled router should not be retried)", got)
	}

	cancel()
	<-done
}

func TestRunnerZabbixTrapperPush(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var received []zabbix.MetricsPayload

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var hdr [13]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				_ = conn.Close()
				continue
			}
			if !bytes.Equal(hdr[0:5], []byte("ZBXD\x01")) {
				_ = conn.Close()
				continue
			}
			bodyLen := binary.LittleEndian.Uint64(hdr[5:13])
			body := make([]byte, bodyLen)
			if _, err := io.ReadFull(conn, body); err != nil {
				_ = conn.Close()
				continue
			}
			var req struct {
				Data []zabbix.TrapperItem `json:"data"`
			}
			if err := json.Unmarshal(body, &req); err == nil && len(req.Data) == 1 {
				var p zabbix.MetricsPayload
				if err := json.Unmarshal([]byte(req.Data[0].Value), &p); err == nil {
					mu.Lock()
					received = append(received, p)
					mu.Unlock()
				}
			}
			_, _ = conn.Write(zabbix.EncodePacket([]byte(`{"response":"success","info":"processed: 1; failed: 0; total: 1"}`)))
			_ = conn.Close()
		}
	}()

	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "config.json")
	statePath := filepath.Join(tempDir, "state.json")

	cfgJSON := fmt.Sprintf(`{
		"config_version": 3,
		"binary_backup_dir": %q,
		"export_dir": %q,
		"state_file": %q,
		"concurrency": 1,
		"timeout_sec": 5,
		"defaults": {"port": 22, "user": "admin", "password": "pwd"},
		"zabbix": {
			"enabled": true,
			"trapper": {
				"enabled": true,
				"server": %q,
				"host": "ros-fleet-ci",
				"item_key": "rosfleet.metrics",
				"timeout_sec": 5
			}
		},
		"routers": [{"name": "R-Zbx", "host": "10.0.0.9"}]
	}`, filepath.Join(tempDir, "bin"), filepath.Join(tempDir, "exp"), statePath, ln.Addr().String())
	if err := os.WriteFile(cfgPath, []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.NewManager(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	stateMgr, err := state.NewManager(statePath, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	r := New(cfgMgr, stateMgr, slog.Default())
	r.backupFn = func(ctx context.Context, eff config.EffectiveRouterConfig, cfg config.Config) notifier.RouterReport {
		stateMgr.UpdateBackupResult(eff.Name, true, nil, 1234, 5678)
		return notifier.RouterReport{Name: eff.Name, Host: eff.Host, Success: true, RscSize: 1234, BackupSize: 5678}
	}

	if _, err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if _, err := r.RunSingle(context.Background(), "R-Zbx"); err != nil {
		t.Fatalf("RunSingle failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 trapper pushes (Run + RunSingle), got %d", len(received))
	}
	for i, p := range received {
		if p.Service.BackupRunning != 0 {
			t.Errorf("push[%d]: Service.BackupRunning = %d, want 0", i, p.Service.BackupRunning)
		}
		if len(p.Routers) != 1 || p.Routers[0].Name != "R-Zbx" || p.Routers[0].StatusCode != zabbix.StatusCodeSuccess {
			t.Errorf("push[%d]: unexpected routers: %+v", i, p.Routers)
		}
	}
}
