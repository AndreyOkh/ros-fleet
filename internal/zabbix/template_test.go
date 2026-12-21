package zabbix

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
	"github.com/AndreyOkh/ros-fleet/internal/gitrepo"
	"github.com/AndreyOkh/ros-fleet/internal/state"
	"github.com/AndreyOkh/ros-fleet/internal/updater"
	"github.com/AndreyOkh/ros-fleet/internal/version"
)

const standardTemplateGroupUUID = "a571c0d144b14fd4a87a9d9b2aa9fcd6"

var (
	uuidHexRegex    = regexp.MustCompile(`^[0-9a-f]{12}4[0-9a-f]{3}[89ab][0-9a-f]{15}$`)
	yamlUUIDRegex   = regexp.MustCompile(`(?m)^\s*(?:-\s*)?uuid:\s*['"]?([^'"\s]+)['"]?`)
	yamlKeyRegex    = regexp.MustCompile(`(?m)^(\s*)(?:-\s*)?key:\s*(.+?)\s*$`)
	yamlExprRegex   = regexp.MustCompile(`(?m)expression:\s*(.+?)\s*$`)
	exprRefRegex    = regexp.MustCompile(`/([^/]+)/([a-zA-Z0-9._\[\]"\{#\}]+)`)
	jsonPathRegex   = regexp.MustCompile(`(?m)^\s*-\s*(.+?)\s*$`)
	protoJPathRegex = regexp.MustCompile(`^\$\.routers\[\?\(@\.name=='\{#ROUTER\.NAME\}'\)\]\.([a-z_]+)\.first\(\)$`)
	yamlValMapRegex = regexp.MustCompile(`(?m)valuemap:\s*\n\s+name:\s*['"]?([^'"\r\n]+)['"]?`)
)

func unquoteYAMLScalar(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		inner := s[1 : len(s)-1]
		inner = strings.ReplaceAll(inner, `\"`, `"`)
		inner = strings.ReplaceAll(inner, `\\`, `\`)
		return inner
	}
	return s
}

func buildSampleJSONMap(t *testing.T) map[string]any {
	t.Helper()
	payload := BuildMetrics(SnapshotInput{
		Config: config.Config{
			Routers: []config.RouterConfig{{Name: "R1", Host: "10.0.0.1"}},
		},
		States: map[string]state.DeviceState{
			"R1": {Name: "R1", Model: "RB4011", Firmware: "7.16", IsOnline: true, Status: state.StatusSuccess, LastBackupAt: time.Now()},
		},
		GitStatus:    gitrepo.GitStatus{Enabled: true, Branch: "main"},
		Version:      version.Info{Version: "2.5.0"},
		UpdateStatus: &updater.CheckResult{UpdateAvailable: false, LatestVersion: "v2.5.0"},
	})
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestZabbixTemplatesValidAndConsistent(t *testing.T) {
	templates := []struct {
		file      string
		name      string
		masterKey string
		masterTyp string
	}{
		{"template_ros_fleet_http.yaml", "ros-fleet MikroTik Backup by HTTP", "rosfleet.metrics.raw", "HTTP_AGENT"},
		{"template_ros_fleet_trapper.yaml", "ros-fleet MikroTik Backup by Trapper", "rosfleet.metrics", "TRAP"},
	}

	sample := buildSampleJSONMap(t)
	globalUUIDs := make(map[string]string)

	for _, tc := range templates {
		t.Run(tc.file, func(t *testing.T) {
			path := filepath.Join("..", "..", "zabbix", tc.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("failed to read template %s: %v", path, err)
			}
			content := string(data)

			// 1. Zabbix 6.0 header and template identity
			if !strings.Contains(content, "version: '6.0'") && !strings.Contains(content, `version: "6.0"`) {
				t.Errorf("template %s missing version '6.0'", tc.file)
			}
			if !strings.Contains(content, "template: "+tc.name) {
				t.Errorf("template %s missing template name %q", tc.file, tc.name)
			}
			if !strings.Contains(content, "type: "+tc.masterTyp) {
				t.Errorf("template %s missing master item type %q", tc.file, tc.masterTyp)
			}
			if !strings.Contains(content, "key: "+tc.masterKey) {
				t.Errorf("template %s missing master item key %q", tc.file, tc.masterKey)
			}
			if strings.Contains(content, "priority: INFORMATION") {
				t.Errorf("template %s uses invalid priority INFORMATION instead of INFO", tc.file)
			}

			// 2. UUIDv4 format, no YAML aliases, and uniqueness (within template and across templates)
			if strings.Contains(content, "&id") || strings.Contains(content, "*id") {
				t.Errorf("template %s contains YAML anchors/aliases (&id/*id)", tc.file)
			}
			localUUIDs := make(map[string]bool)
			for _, m := range yamlUUIDRegex.FindAllStringSubmatch(content, -1) {
				u := m[1]
				if !uuidHexRegex.MatchString(u) {
					t.Errorf("invalid UUIDv4 %q in %s (want 32 lowercase hex RFC 4122 v4)", u, tc.file)
				}
				if localUUIDs[u] {
					t.Errorf("duplicate UUID %q within %s", u, tc.file)
				}
				localUUIDs[u] = true
				if u != standardTemplateGroupUUID {
					if prev, exists := globalUUIDs[u]; exists {
						t.Errorf("UUID %q in %s collides with %s", u, tc.file, prev)
					}
					globalUUIDs[u] = tc.file
				}
			}
			if len(localUUIDs) < 30 {
				t.Errorf("expected at least 30 UUIDs in %s, got %d", tc.file, len(localUUIDs))
			}

			// 3. Collect declared item keys (excluding master_item references)
			declaredKeys := make(map[string]bool)
			lines := strings.Split(content, "\n")
			for i, line := range lines {
				if strings.TrimSpace(line) == "master_item:" {
					continue
				}
				if i > 0 && strings.TrimSpace(lines[i-1]) == "master_item:" {
					// Check master_item references the template master key
					if !strings.Contains(line, "key: "+tc.masterKey) {
						t.Errorf("line %d in %s: unexpected master_item ref %q (want %q)", i+1, tc.file, strings.TrimSpace(line), tc.masterKey)
					}
					continue
				}
				if m := yamlKeyRegex.FindStringSubmatch(line); m != nil {
					key := unquoteYAMLScalar(m[2])
					// Skip graph item refs (nested under item:)
					if i > 0 && strings.TrimSpace(lines[i-1]) == "host: "+tc.name {
						if !declaredKeys[key] {
							t.Errorf("line %d in %s: graph references unknown key %q", i+1, tc.file, key)
						}
						continue
					}
					declaredKeys[key] = true
				}
			}

			// 4. Verify all CHAR/TEXT items have trends: '0'
			for i, line := range lines {
				trimmed := strings.TrimSpace(line)
				if trimmed == "value_type: CHAR" || trimmed == "value_type: TEXT" {
					start := i - 6
					if start < 0 {
						start = 0
					}
					end := i + 6
					if end > len(lines) {
						end = len(lines)
					}
					window := strings.Join(lines[start:end], "\n")
					if !strings.Contains(window, "trends: '0'") && !strings.Contains(window, `trends: "0"`) {
						t.Errorf("line %d in %s: %s item missing trends: '0'", i+1, tc.file, trimmed)
					}
				}
			}

			// 5. Verify valuemaps referenced exist in valuemaps section
			vmDefined := map[string]bool{
				"ros-fleet Backup Status": true,
				"ros-fleet Boolean":       true,
				"ros-fleet Device State":  true,
				"ros-fleet Service State": true,
			}
			for _, m := range yamlValMapRegex.FindAllStringSubmatch(content, -1) {
				if !vmDefined[m[1]] {
					t.Errorf("template %s references undefined valuemap %q", tc.file, m[1])
				}
			}

			// 6. Verify trigger expressions reference this template name and existing keys
			for _, m := range yamlExprRegex.FindAllStringSubmatch(content, -1) {
				expr := unquoteYAMLScalar(m[1])
				refs := exprRefRegex.FindAllStringSubmatch(expr, -1)
				if len(refs) == 0 {
					t.Errorf("template %s trigger expression has no item references: %q", tc.file, expr)
				}
				for _, ref := range refs {
					refTpl, refKey := ref[1], ref[2]
					if refTpl != tc.name {
						t.Errorf("template %s trigger expression references wrong template %q in %q", tc.file, refTpl, expr)
					}
					if !declaredKeys[refKey] {
						t.Errorf("template %s trigger expression references unknown key %q in %q", tc.file, refKey, expr)
					}
				}
			}

			// 7. Verify all JSONPath preprocessing entries match BuildMetrics JSON structure
			routersSlice := sample["routers"].([]any)
			sampleRouter := routersSlice[0].(map[string]any)
			for _, m := range jsonPathRegex.FindAllStringSubmatch(content, -1) {
				jp := unquoteYAMLScalar(m[1])
				if !strings.HasPrefix(jp, "$.") {
					continue
				}
				switch {
				case jp == "$.routers":
					continue
				case strings.HasPrefix(jp, "$.routers["):
					pm := protoJPathRegex.FindStringSubmatch(jp)
					if pm == nil {
						t.Errorf("template %s has unexpected router JSONPath %q", tc.file, jp)
						continue
					}
					if _, ok := sampleRouter[pm[1]]; !ok {
						t.Errorf("template %s JSONPath %q references missing router field %q", tc.file, jp, pm[1])
					}
				case strings.Count(jp, ".") == 2:
					parts := strings.Split(strings.TrimPrefix(jp, "$."), ".")
					section, field := parts[0], parts[1]
					secMap, ok := sample[section].(map[string]any)
					if !ok {
						t.Errorf("template %s JSONPath %q references missing section %q", tc.file, jp, section)
						continue
					}
					if _, ok := secMap[field]; !ok {
						t.Errorf("template %s JSONPath %q references missing field %q in %q", tc.file, jp, field, section)
					}
				}
			}
		})
	}
}
