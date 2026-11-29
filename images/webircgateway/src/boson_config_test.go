package webircgateway

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func follower(t *testing.T, env map[string]string) (*bosonFollower, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boson.yaml")
	return &bosonFollower{path: path, pol: mustPolicy(t, env), log: t.Logf}, path
}

func write(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	// a new mtime even within the file system's clock granularity
	later := time.Now().Add(time.Duration(len(s)) * time.Millisecond)
	os.Chtimes(path, later, later)
}

func refusedPort(p *bosonPolicy, port int) bool {
	return strings.HasPrefix(p.decide("irc.example.net", port, true).refused, "Gateway refused (port)")
}

// The file's webirc: keys win over the variables, absent keys fall back to
// them, and changes apply without a restart.
func TestConfigFileFollowed(t *testing.T) {
	f, path := follower(t, map[string]string{"WEBIRC_EXTRA_PORTS": "6680", "WEBIRC_UPSTREAM_DENY": "bad.example"})
	f.check(true) // no file yet: the variables
	if refusedPort(f.pol, 6680) || !refusedPort(f.pol, 4353) {
		t.Fatal("without a file the variables should apply")
	}

	write(t, path, "version: 1\nwebirc:\n  extra_ports: [4353, \"8000-8001\"]\n")
	f.check(false)
	for _, port := range []int{4353, 8000, 8001, 6697} {
		if refusedPort(f.pol, port) {
			t.Errorf("port %d refused", port)
		}
	}
	if !refusedPort(f.pol, 6680) {
		t.Error("the file's extra_ports should replace the variable's")
	}
	if d := f.pol.decide("bad.example", 6697, true); !strings.Contains(d.refused, "(denied)") {
		t.Error("an absent upstream_deny should keep the variable's")
	}

	write(t, path, "version: 1\nwebirc:\n  extra_ports: []\n  upstream_allow: [\"*.libera.chat\"]\n")
	f.check(false)
	if !refusedPort(f.pol, 4353) {
		t.Error("removed port still allowed")
	}
	if d := f.pol.decide("irc.oftc.net", 6697, true); !strings.Contains(d.refused, "(denied)") {
		t.Error("upstream_allow not applied")
	}
	if d := f.pol.decide("irc.libera.chat", 6697, true); d.refused != "" {
		t.Error(d.refused)
	}

	// back to the variables when the section goes
	write(t, path, "version: 1\n")
	f.check(false)
	if refusedPort(f.pol, 6680) {
		t.Error("absent section should fall back to the variables")
	}
}

// A broken file, or a port that may never be opened, keeps the last good
// lists and is reported with its line.
func TestConfigFileBadKeepsLastGood(t *testing.T) {
	f, path := follower(t, nil)
	write(t, path, "version: 1\nwebirc:\n  extra_ports: [4353]\n")
	f.check(false)
	for _, bad := range []string{
		"version: 1\nwebirc:\n  extra_ports: [25]\n",
		"version: 1\nwebirc:\n  extra_ports: [5432]\n",
		"version: 1\nwebirc:\n  extra_ports: [\"5000-5500\"]\n", // takes in 5432
		"version: 1\nwebirc:\n  extra_ports: [\"abc\"]\n",
		"version: 1\nwebirc:\n  extra_ports: [[1]]\n",
		"version: 1\nwebirc: [\n",
		"version: 2\n",
	} {
		write(t, path, bad)
		f.check(false)
		if refusedPort(f.pol, 4353) {
			t.Errorf("%q: the last good lists weren't kept", bad)
		}
		rec := httptest.NewRecorder()
		f.statusJSON(rec, httptest.NewRequest("GET", "/internal/config/status", nil))
		var st bosonConfigStatus
		json.Unmarshal(rec.Body.Bytes(), &st)
		if st.OK || st.Error == nil {
			t.Errorf("%q: status %s", bad, rec.Body.String())
		}
	}
	write(t, path, "version: 1\nwebirc:\n  extra_ports: [25]\n")
	f.check(false)
	if !strings.Contains(*f.status.Error, "line 3") || !strings.Contains(*f.status.Error, "system port") {
		t.Errorf("error %q", *f.status.Error)
	}
	write(t, path, "version: 1\nwebirc:\n  extra_ports: [4353]\n")
	f.check(false)
	if !f.status.OK || f.status.Error != nil || f.status.LoadedAt == nil || len(f.status.RestartRequired) != 0 {
		t.Errorf("status after a good file: %+v", f.status)
	}
}

// Ports that may never be opened: from the variable they're left out
// (the gateway still starts); the IRC defaults are always there.
func TestForbiddenPorts(t *testing.T) {
	p := mustPolicy(t, map[string]string{"WEBIRC_EXTRA_PORTS": "22, 8080, 4353"})
	if !refusedPort(p, 22) || !refusedPort(p, 8080) || refusedPort(p, 4353) {
		t.Error("forbidden ports from the variable")
	}
	for _, port := range []int{1, 25, 80, 443, 587, 1023, 3306, 5432, 6379, 27017} {
		if bosonPortAllowed(port) == "" {
			t.Errorf("port %d allowed", port)
		}
	}
	for _, port := range []int{4353, 5000, 6697, 8000, 16667} {
		if why := bosonPortAllowed(port); why != "" {
			t.Errorf("port %d: %s", port, why)
		}
	}
	if _, err := loadBosonPolicy(envOf(map[string]string{"WEBIRC_EXTRA_PORTS": "x"})); err == nil {
		t.Error("a malformed variable should still stop the gateway")
	}
}
