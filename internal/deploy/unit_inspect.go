package deploy

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/izzamoe/auto-deploy/internal/store"
)

// UnitInspection is what is on the host for the unit of an app (003 FR-061, G). It is
// read-only: nothing is written.
type UnitInspection struct {
	// Present: the unit file exists.
	Present bool
	// Managed: auto-deploy wrote it (the marker is its first line). Apply refuses to
	// overwrite an unmanaged unit (409 unit_unmanaged).
	Managed bool
	// UnitDrift: a managed unit differs from a fresh render of the app (arguments, user,
	// hardening, the EnvironmentFile= line).
	UnitDrift bool
	// EnvFileDrift: the env file differs from what the stored variables would render
	// (absent counts as empty; a stale file of a removed variable counts as drift).
	EnvFileDrift bool
}

// InspectUnit inspects the unit and env file of app. app must carry its EnvVars and Args
// (the same preparation as PreviewServiceUnit). Errors read as "not present / no drift":
// an unreadable unit cannot be claimed as managed.
func InspectUnit(app store.App) UnitInspection {
	var out UnitInspection
	_, fileName, err := serviceUnitBaseAndFile(app.ServiceName)
	if err != nil {
		return out
	}
	content, err := os.ReadFile(filepath.Join(systemdUnitDir, fileName))
	if err != nil {
		return out
	}
	out.Present = true
	firstLine, _, _ := strings.Cut(string(content), "\n")
	out.Managed = firstLine == generatedUnitMarker
	if !out.Managed {
		return out
	}
	out.UnitDrift = string(content) != RenderServiceUnit(app)
	if path, err := EnvFilePath(app.ServiceName); err == nil {
		want := ""
		if len(app.EnvVars) > 0 {
			if rendered, rerr := RenderEnvFile(app.EnvVars); rerr == nil {
				want = rendered
			}
		}
		have, rerr := os.ReadFile(path)
		if rerr != nil {
			have = nil
		}
		out.EnvFileDrift = string(have) != want
	}
	return out
}

// ServiceDetails is what systemd reports about a service (003 G).
type ServiceDetails struct {
	ActiveState string
	SubState    string
	NRestarts   *int
	Since       *time.Time
}

// InspectService reads the state of serviceName with systemctl show. When systemd cannot
// answer the state is "unknown" and the counters are nil: no value is ever invented.
func InspectService(serviceName string) ServiceDetails {
	unknown := ServiceDetails{ActiveState: "unknown"}
	if strings.TrimSpace(serviceName) == "" {
		return unknown
	}
	out, err := systemctlUnit("show", serviceName, "-p", "ActiveState,SubState,NRestarts,ActiveEnterTimestamp")
	if err != nil && len(out) == 0 {
		return unknown
	}
	d := ServiceDetails{}
	for _, line := range strings.Split(string(out), "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "ActiveState":
			d.ActiveState = val
		case "SubState":
			d.SubState = val
		case "NRestarts":
			if n, err := strconv.Atoi(val); err == nil {
				d.NRestarts = &n
			}
		case "ActiveEnterTimestamp":
			// "Mon 2026-12-07 10:11:12 UTC"; empty when the unit never ran.
			if t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", val); err == nil {
				d.Since = &t
			}
		}
	}
	if d.ActiveState == "" {
		return unknown
	}
	return d
}
