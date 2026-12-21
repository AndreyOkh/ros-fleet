package zabbix

import (
	"sort"
	"strings"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
	"github.com/AndreyOkh/ros-fleet/internal/gitrepo"
	"github.com/AndreyOkh/ros-fleet/internal/state"
	"github.com/AndreyOkh/ros-fleet/internal/updater"
	"github.com/AndreyOkh/ros-fleet/internal/version"
)

// Backup status numeric codes mapped to Zabbix value map "ros-fleet Backup Status".
const (
	StatusCodeNever   = 0
	StatusCodeSuccess = 1
	StatusCodeRunning = 2
	StatusCodeError   = 3
)

// RetryInfo captures retry queue status for a single router without leaking runner internals.
type RetryInfo struct {
	Pending  bool
	Attempts int
}

// SnapshotInput provides all inputs required to construct a zero-leak Zabbix metrics snapshot.
type SnapshotInput struct {
	Config        config.Config
	States        map[string]state.DeviceState
	GitStatus     gitrepo.GitStatus
	BackupRunning bool
	Retries       map[string]RetryInfo
	StartedAt     time.Time
	Now           time.Time
	NextRunAt     time.Time
	Version       version.Info
	UpdateStatus  *updater.CheckResult
}

// MetricsPayload is the root JSON payload returned by GET /api/zabbix/metrics
// and pushed via Zabbix Trapper/Sender. Fields intentionally omit `omitempty`
// so Zabbix JSONPath preprocessing never marks dependent items as unsupported.
type MetricsPayload struct {
	GeneratedAt int64           `json:"generated_at"`
	Service     ServiceMetrics  `json:"service"`
	Summary     SummaryMetrics  `json:"summary"`
	Git         GitMetrics      `json:"git"`
	Routers     []RouterMetrics `json:"routers"`
}

// ServiceMetrics describes ros-fleet daemon health and runtime status.
type ServiceMetrics struct {
	Up              int    `json:"up"`
	Version         string `json:"version"`
	Commit          string `json:"commit"`
	UptimeSec       int64  `json:"uptime_sec"`
	BackupRunning   int    `json:"backup_running"`
	PendingRetries  int    `json:"pending_retries"`
	NextRunAt       int64  `json:"next_run_at"`
	UpdateAvailable int    `json:"update_available"`
	LatestVersion   string `json:"latest_version"`
}

// SummaryMetrics aggregates counts across configured routers.
// Online/Offline/Success/Failed/Running/NeverRun count only enabled routers
// so intentionally disabled devices do not trigger false alerts.
type SummaryMetrics struct {
	TotalRouters    int `json:"total_routers"`
	EnabledRouters  int `json:"enabled_routers"`
	DisabledRouters int `json:"disabled_routers"`
	OnlineRouters   int `json:"online_routers"`
	OfflineRouters  int `json:"offline_routers"`
	SuccessRouters  int `json:"success_routers"`
	FailedRouters   int `json:"failed_routers"`
	RunningRouters  int `json:"running_routers"`
	NeverRunRouters int `json:"never_run_routers"`
}

// GitMetrics describes export repository synchronization state.
type GitMetrics struct {
	Enabled        int    `json:"enabled"`
	Branch         string `json:"branch"`
	HasRemote      int    `json:"has_remote"`
	AutoPush       int    `json:"auto_push"`
	Ahead          int    `json:"ahead"`
	NeedsPush      int    `json:"needs_push"`
	LastCommitAt   int64  `json:"last_commit_at"`
	LastPushAt     int64  `json:"last_push_at"`
	LastCommitHash string `json:"last_commit_hash"`
	HasError       int    `json:"has_error"`
	LastError      string `json:"last_error"`
}

// RouterMetrics describes telemetry and backup status for a single router.
// No credentials, SSH keys, or backup passwords are ever included.
type RouterMetrics struct {
	Name             string `json:"name"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	Enabled          int    `json:"enabled"`
	Model            string `json:"model"`
	Firmware         string `json:"firmware"`
	Uptime           string `json:"uptime"`
	IsOnline         int    `json:"is_online"`
	Status           string `json:"status"`
	StatusCode       int    `json:"status_code"`
	LastSeenAt       int64  `json:"last_seen_at"`
	LastBackupAt     int64  `json:"last_backup_at"`
	LastBackupAgeSec int64  `json:"last_backup_age_sec"`
	LastRscSize      int64  `json:"last_rsc_size"`
	LastBinSize      int64  `json:"last_bin_size"`
	LastError        string `json:"last_error"`
	RetryPending     int    `json:"retry_pending"`
	RetryAttempts    int    `json:"retry_attempts"`
}

// BuildMetrics constructs a deterministic, zero-leak MetricsPayload from SnapshotInput.
func BuildMetrics(in SnapshotInput) MetricsPayload {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	var uptimeSec int64
	if !in.StartedAt.IsZero() && now.After(in.StartedAt) {
		uptimeSec = int64(now.Sub(in.StartedAt).Seconds())
	}

	var nextRunUnix int64
	if !in.NextRunAt.IsZero() {
		nextRunUnix = in.NextRunAt.Unix()
	}

	updateAvailable := 0
	latestVersion := ""
	if in.UpdateStatus != nil {
		if in.UpdateStatus.UpdateAvailable {
			updateAvailable = 1
		}
		latestVersion = in.UpdateStatus.LatestVersion
	}

	pendingRetries := 0
	for _, ri := range in.Retries {
		if ri.Pending {
			pendingRetries++
		}
	}

	var lastCommitAt, lastPushAt int64
	if !in.GitStatus.LastCommitAt.IsZero() {
		lastCommitAt = in.GitStatus.LastCommitAt.Unix()
	}
	if !in.GitStatus.LastPushAt.IsZero() {
		lastPushAt = in.GitStatus.LastPushAt.Unix()
	}

	gitHasError := 0
	if strings.TrimSpace(in.GitStatus.LastError) != "" {
		gitHasError = 1
	}

	payload := MetricsPayload{
		GeneratedAt: now.Unix(),
		Service: ServiceMetrics{
			Up:              1,
			Version:         in.Version.Version,
			Commit:          in.Version.Commit,
			UptimeSec:       uptimeSec,
			BackupRunning:   boolToInt(in.BackupRunning),
			PendingRetries:  pendingRetries,
			NextRunAt:       nextRunUnix,
			UpdateAvailable: updateAvailable,
			LatestVersion:   latestVersion,
		},
		Summary: SummaryMetrics{
			TotalRouters: len(in.Config.Routers),
		},
		Git: GitMetrics{
			Enabled:        boolToInt(in.GitStatus.Enabled),
			Branch:         in.GitStatus.Branch,
			HasRemote:      boolToInt(in.GitStatus.HasRemote),
			AutoPush:       boolToInt(in.GitStatus.AutoPush),
			Ahead:          in.GitStatus.Ahead,
			NeedsPush:      boolToInt(in.GitStatus.NeedsPush),
			LastCommitAt:   lastCommitAt,
			LastPushAt:     lastPushAt,
			LastCommitHash: in.GitStatus.LastCommitHash,
			HasError:       gitHasError,
			LastError:      in.GitStatus.LastError,
		},
		Routers: make([]RouterMetrics, 0, len(in.Config.Routers)),
	}

	for _, rc := range in.Config.Routers {
		// Only read Host and Port from Effective; never touch passwords, keys, or passphrases.
		eff := rc.Effective(in.Config.Defaults)
		enabled := rc.IsEnabled()

		st, hasState := in.States[rc.Name]
		model := "Unknown"
		firmware := "Unknown"
		uptime := ""
		isOnline := 0
		status := state.StatusNeverRun
		var lastSeenUnix, lastBackupUnix, lastBackupAgeSec int64
		var lastRscSize, lastBinSize int64
		lastErr := ""

		if hasState {
			if strings.TrimSpace(st.Model) != "" {
				model = st.Model
			}
			if strings.TrimSpace(st.Firmware) != "" {
				firmware = st.Firmware
			}
			uptime = st.Uptime
			isOnline = boolToInt(st.IsOnline)
			if st.Status != "" {
				status = st.Status
			}
			if !st.LastSeen.IsZero() {
				lastSeenUnix = st.LastSeen.Unix()
			}
			if !st.LastBackupAt.IsZero() {
				lastBackupUnix = st.LastBackupAt.Unix()
				if now.After(st.LastBackupAt) {
					lastBackupAgeSec = int64(now.Sub(st.LastBackupAt).Seconds())
				}
			}
			lastRscSize = st.LastBackupRscSize
			lastBinSize = st.LastBackupBinSize
			lastErr = st.LastError
		}

		statusCode := backupStatusCode(status)

		retryPending := 0
		retryAttempts := 0
		if ri, ok := in.Retries[rc.Name]; ok && ri.Pending {
			retryPending = 1
			retryAttempts = ri.Attempts
		}

		if enabled {
			payload.Summary.EnabledRouters++
			if isOnline == 1 {
				payload.Summary.OnlineRouters++
			} else {
				payload.Summary.OfflineRouters++
			}
			switch status {
			case state.StatusSuccess:
				payload.Summary.SuccessRouters++
			case state.StatusError:
				payload.Summary.FailedRouters++
			case state.StatusRunning:
				payload.Summary.RunningRouters++
			default:
				payload.Summary.NeverRunRouters++
			}
		} else {
			payload.Summary.DisabledRouters++
		}

		payload.Routers = append(payload.Routers, RouterMetrics{
			Name:             rc.Name,
			Host:             eff.Host,
			Port:             eff.Port,
			Enabled:          boolToInt(enabled),
			Model:            model,
			Firmware:         firmware,
			Uptime:           uptime,
			IsOnline:         isOnline,
			Status:           string(status),
			StatusCode:       statusCode,
			LastSeenAt:       lastSeenUnix,
			LastBackupAt:     lastBackupUnix,
			LastBackupAgeSec: lastBackupAgeSec,
			LastRscSize:      lastRscSize,
			LastBinSize:      lastBinSize,
			LastError:        lastErr,
			RetryPending:     retryPending,
			RetryAttempts:    retryAttempts,
		})
	}

	sort.Slice(payload.Routers, func(i, j int) bool {
		return payload.Routers[i].Name < payload.Routers[j].Name
	})

	return payload
}

func backupStatusCode(status state.BackupStatus) int {
	switch status {
	case state.StatusSuccess:
		return StatusCodeSuccess
	case state.StatusRunning:
		return StatusCodeRunning
	case state.StatusError:
		return StatusCodeError
	default:
		return StatusCodeNever
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
