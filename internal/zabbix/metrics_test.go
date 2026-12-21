package zabbix

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
	"github.com/AndreyOkh/ros-fleet/internal/gitrepo"
	"github.com/AndreyOkh/ros-fleet/internal/state"
	"github.com/AndreyOkh/ros-fleet/internal/updater"
	"github.com/AndreyOkh/ros-fleet/internal/version"
)

func boolPtr(b bool) *bool { return &b }

func TestBuildMetrics_SummarySortingAndZeroLeak(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	started := now.Add(-125 * time.Second)
	nextRun := now.Add(2 * time.Hour)
	lastBackupSuccess := now.Add(-3600 * time.Second)
	lastBackupFuture := now.Add(10 * time.Minute) // simulate clock skew

	const (
		secretDefPass     = "SUPER_SECRET_DEFAULT_PASS"
		secretRouterPass  = "SUPER_SECRET_ROUTER_PASS"
		secretBackupPass  = "SUPER_SECRET_BACKUP_PASS"
		secretKeyPass     = "SUPER_SECRET_KEY_PASSPHRASE"
		secretGitToken    = "ghp_SUPER_SECRET_GIT_TOKEN"
		secretZabbixToken = "SUPER_SECRET_ZABBIX_TOKEN"
	)

	cfg := config.Config{
		Defaults: config.DefaultsConfig{
			Port:                 2202,
			User:                 "backup",
			Password:             secretDefPass,
			PrivateKeyPassphrase: secretKeyPass,
			BackupPassword:       secretBackupPass,
		},
		Git: config.GitConfig{
			Enabled:     true,
			AccessToken: secretGitToken,
		},
		Zabbix: config.ZabbixConfig{
			Enabled:  true,
			APIToken: secretZabbixToken,
		},
		Routers: []config.RouterConfig{
			{Name: "Z-Router-Success", Host: "10.0.0.3", Enabled: boolPtr(true)},
			{Name: "A-Router-Error", Host: "10.0.0.1", Port: 2222, Password: secretRouterPass, Enabled: boolPtr(true)},
			{Name: "B-Router-Never", Host: "10.0.0.2", Enabled: boolPtr(true)},
			{Name: "C-Router-Running", Host: "10.0.0.4", Enabled: boolPtr(true)},
			{Name: "D-Router-Disabled-Failed", Host: "10.0.0.5", Enabled: boolPtr(false)},
		},
	}

	states := map[string]state.DeviceState{
		"Z-Router-Success": {
			Name:              "Z-Router-Success",
			Model:             "CCR2004",
			Firmware:          "7.16.1",
			Uptime:            "5d12h",
			IsOnline:          true,
			Status:            state.StatusSuccess,
			LastSeen:          lastBackupSuccess,
			LastBackupAt:      lastBackupSuccess,
			LastBackupRscSize: 4096,
			LastBackupBinSize: 65536,
		},
		"A-Router-Error": {
			Name:         "A-Router-Error",
			Model:        "RB4011",
			Firmware:     "7.15",
			IsOnline:     false,
			Status:       state.StatusError,
			LastBackupAt: lastBackupFuture, // clock skew must clamp age to 0
			LastError:    "ssh dial timeout",
		},
		"C-Router-Running": {
			Name:     "C-Router-Running",
			IsOnline: true,
			Status:   state.StatusRunning,
		},
		"D-Router-Disabled-Failed": {
			Name:      "D-Router-Disabled-Failed",
			IsOnline:  false,
			Status:    state.StatusError,
			LastError: "disabled device error",
		},
	}

	payload := BuildMetrics(SnapshotInput{
		Config: cfg,
		States: states,
		GitStatus: gitrepo.GitStatus{
			Enabled:        true,
			Branch:         "main",
			HasRemote:      true,
			AutoPush:       true,
			Ahead:          2,
			NeedsPush:      true,
			LastCommitAt:   now.Add(-30 * time.Minute),
			LastPushAt:     now.Add(-2 * time.Hour),
			LastCommitHash: "abc1234",
			LastError:      "push rejected",
		},
		BackupRunning: true,
		Retries: map[string]RetryInfo{
			"A-Router-Error": {Pending: true, Attempts: 2},
			"Z-Router-Done":  {Pending: false, Attempts: 1},
		},
		StartedAt: started,
		Now:       now,
		NextRunAt: nextRun,
		Version:   version.Info{Version: "2.5.0", Commit: "deadbeef"},
		UpdateStatus: &updater.CheckResult{
			UpdateAvailable: true,
			LatestVersion:   "v2.6.0",
		},
	})

	// Service assertions
	if payload.Service.Up != 1 {
		t.Errorf("Service.Up = %d, want 1", payload.Service.Up)
	}
	if payload.Service.UptimeSec != 125 {
		t.Errorf("Service.UptimeSec = %d, want 125", payload.Service.UptimeSec)
	}
	if payload.Service.BackupRunning != 1 {
		t.Errorf("Service.BackupRunning = %d, want 1", payload.Service.BackupRunning)
	}
	if payload.Service.PendingRetries != 1 {
		t.Errorf("Service.PendingRetries = %d, want 1", payload.Service.PendingRetries)
	}
	if payload.Service.UpdateAvailable != 1 || payload.Service.LatestVersion != "v2.6.0" {
		t.Errorf("unexpected update info: %+v", payload.Service)
	}
	if payload.Service.NextRunAt != nextRun.Unix() {
		t.Errorf("NextRunAt = %d, want %d", payload.Service.NextRunAt, nextRun.Unix())
	}

	// Summary assertions: disabled router MUST NOT count in failed/offline
	s := payload.Summary
	if s.TotalRouters != 5 || s.EnabledRouters != 4 || s.DisabledRouters != 1 {
		t.Errorf("unexpected totals: %+v", s)
	}
	if s.OnlineRouters != 2 || s.OfflineRouters != 2 {
		t.Errorf("unexpected online/offline counts (enabled only): %+v", s)
	}
	if s.SuccessRouters != 1 || s.FailedRouters != 1 || s.RunningRouters != 1 || s.NeverRunRouters != 1 {
		t.Errorf("unexpected status counts (enabled only): %+v", s)
	}

	// Git assertions
	if payload.Git.Enabled != 1 || payload.Git.HasError != 1 || payload.Git.NeedsPush != 1 || payload.Git.Ahead != 2 {
		t.Errorf("unexpected git metrics: %+v", payload.Git)
	}

	// Sorting assertions
	wantOrder := []string{"A-Router-Error", "B-Router-Never", "C-Router-Running", "D-Router-Disabled-Failed", "Z-Router-Success"}
	for i, wantName := range wantOrder {
		if payload.Routers[i].Name != wantName {
			t.Errorf("Routers[%d].Name = %q, want %q", i, payload.Routers[i].Name, wantName)
		}
	}

	// A-Router-Error assertions (port override, retry info, age clamped >= 0)
	rErr := payload.Routers[0]
	if rErr.Port != 2222 || rErr.StatusCode != StatusCodeError || rErr.RetryPending != 1 || rErr.RetryAttempts != 2 {
		t.Errorf("unexpected A-Router-Error: %+v", rErr)
	}
	if rErr.LastBackupAgeSec != 0 {
		t.Errorf("expected clock-skew age clamped to 0, got %d", rErr.LastBackupAgeSec)
	}

	// B-Router-Never assertions (missing state defaults)
	rNever := payload.Routers[1]
	if rNever.Model != "Unknown" || rNever.Firmware != "Unknown" || rNever.Status != "never" || rNever.StatusCode != StatusCodeNever || rNever.Port != 2202 {
		t.Errorf("unexpected B-Router-Never: %+v", rNever)
	}

	// Z-Router-Success assertions
	rOk := payload.Routers[4]
	if rOk.StatusCode != StatusCodeSuccess || rOk.LastBackupAgeSec != 3600 || rOk.LastRscSize != 4096 || rOk.LastBinSize != 65536 {
		t.Errorf("unexpected Z-Router-Success: %+v", rOk)
	}

	// Zero-leak JSON check & required keys check (no omitempty dropping)
	rawBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	rawJSON := string(rawBytes)
	for _, secret := range []string{secretDefPass, secretRouterPass, secretBackupPass, secretKeyPass, secretGitToken, secretZabbixToken} {
		if strings.Contains(rawJSON, secret) {
			t.Errorf("metrics JSON leaked secret %q!", secret)
		}
	}
	for _, requiredKey := range []string{
		`"generated_at"`, `"service"`, `"summary"`, `"git"`, `"routers"`,
		`"last_backup_age_sec"`, `"last_error"`, `"retry_pending"`, `"retry_attempts"`,
		`"latest_version"`, `"last_commit_hash"`,
	} {
		if !strings.Contains(rawJSON, requiredKey) {
			t.Errorf("expected JSON key %s to be always present", requiredKey)
		}
	}
}

func TestBuildMetrics_EmptyRoutersIsEmptyJSONArray(t *testing.T) {
	payload := BuildMetrics(SnapshotInput{})
	if payload.Routers == nil {
		t.Fatalf("expected non-nil Routers slice")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	if !strings.Contains(string(raw), `"routers":[]`) {
		t.Errorf("expected empty JSON array for routers, got: %s", string(raw))
	}
}
