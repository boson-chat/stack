// Named zzz_ so its init runs after zz_boson_policy.go's, whose policy it
// follows the config file for (inits run per file in name order).

package webircgateway

// The stack config file (docs/config.md): the webirc: section sets the
// gateway's extra ports, any port and allow/deny lists, followed while the gateway
// runs. A key in the file wins over its WEBIRC_* variable; an absent key
// falls back to the variable. A file that doesn't parse, or a value that
// isn't allowed, is never used: the last good lists stay, and the error is
// logged and reported on the internal listener:
//
//	BOSON_CONFIG            the file (unset: variables only)
//	WEBIRC_INTERNAL_LISTEN  GET /internal/config/status (default :8081;
//	                        never routed by Traefik)
//
//	webirc:
//	  extra_ports: [6680, "8000-8001"]
//	  any_port: false   # true: any port from 1024 up but bosonForbiddenPorts
//	  upstream_allow: ["*.libera.chat"]
//	  upstream_deny: ["irc.example.org"]

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// bosonFileSection is the webirc: section; nil fields are absent keys.
type bosonFileSection struct {
	ExtraPorts    *[]yaml.Node `yaml:"extra_ports"`
	AnyPort       *bool        `yaml:"any_port"`
	UpstreamAllow *[]string    `yaml:"upstream_allow"`
	UpstreamDeny  *[]string    `yaml:"upstream_deny"`
}

type bosonFile struct {
	Version int               `yaml:"version"`
	WebIRC  *bosonFileSection `yaml:"webirc"`
}

// bosonConfigStatus is /internal/config/status.
type bosonConfigStatus struct {
	LoadedAt        *time.Time `json:"loaded_at"`
	FileMtime       *time.Time `json:"file_mtime"`
	OK              bool       `json:"ok"`
	Error           *string    `json:"error"`
	RestartRequired []string   `json:"restart_required"`
}

type bosonFollower struct {
	path string
	pol  *bosonPolicy
	log  func(format string, args ...interface{})

	mu     sync.Mutex
	mtime  time.Time
	size   int64
	status bosonConfigStatus
}

// listsFromFile is the lists the file's content asks for, with absent
// keys from the variables.
func (p *bosonPolicy) listsFromFile(data []byte) (*bosonLists, error) {
	var f bosonFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("version: %d isn't a version this gateway reads (want 1)", f.Version)
	}
	extra, anyPort, allow, deny := p.envExtra, p.envAnyPort, p.envAllow, p.envDeny
	if w := f.WebIRC; w != nil {
		if w.ExtraPorts != nil {
			extra = nil
			for _, n := range *w.ExtraPorts {
				v := strings.TrimSpace(n.Value)
				if n.Kind != yaml.ScalarNode || v == "" {
					return nil, fmt.Errorf("line %d: webirc.extra_ports: entries are ports (6680) or ranges (\"8000-8001\")", n.Line)
				}
				if _, err := parsePorts([]string{v}); err != nil {
					return nil, fmt.Errorf("line %d: webirc.extra_ports: %w", n.Line, err)
				}
				extra = append(extra, v)
			}
		}
		if w.AnyPort != nil {
			anyPort = *w.AnyPort
		}
		if w.UpstreamAllow != nil {
			allow = *w.UpstreamAllow
		}
		if w.UpstreamDeny != nil {
			deny = *w.UpstreamDeny
		}
	}
	l, err := buildLists(extra, anyPort, allow, deny)
	if err != nil {
		return nil, fmt.Errorf("webirc: %w", err)
	}
	return l, nil
}

// check loads the file when it changed (or force). A missing file means the
// variables alone.
func (f *bosonFollower) check(force bool) {
	st, err := os.Stat(f.path)
	f.mu.Lock()
	defer f.mu.Unlock()
	if errors.Is(err, os.ErrNotExist) {
		if force || !f.mtime.IsZero() {
			f.pol.lists.Store(f.pol.envLists())
			f.mtime, f.size = time.Time{}, 0
			now := time.Now().UTC()
			f.status = bosonConfigStatus{LoadedAt: &now, OK: true, RestartRequired: []string{}}
		}
		return
	}
	if err != nil {
		f.fail(nil, err)
		return
	}
	if !force && st.ModTime().Equal(f.mtime) && st.Size() == f.size {
		return
	}
	f.mtime, f.size = st.ModTime(), st.Size()
	mt := st.ModTime().UTC()
	data, err := os.ReadFile(f.path)
	if err != nil {
		f.fail(&mt, err)
		return
	}
	l, err := f.pol.listsFromFile(data)
	if err != nil {
		f.fail(&mt, err)
		return
	}
	f.pol.lists.Store(l)
	now := time.Now().UTC()
	f.status = bosonConfigStatus{LoadedAt: &now, FileMtime: &mt, OK: true, RestartRequired: []string{}}
	ports := fmt.Sprintf("%d ports", len(l.ports))
	if l.anyPort {
		ports = "any port but system and well-known services' ports"
	}
	f.log("config: loaded %s (%s, %d allowed, %d denied hosts)", f.path, ports, len(l.allow), len(l.deny))
}

// fail keeps the last good lists and reports err (f.mu held).
func (f *bosonFollower) fail(mt *time.Time, err error) {
	msg := err.Error()
	f.status.OK, f.status.Error, f.status.FileMtime = false, &msg, mt
	if f.status.RestartRequired == nil {
		f.status.RestartRequired = []string{}
	}
	f.log("config: %s not used, keeping the last good settings: %s", f.path, msg)
}

func (f *bosonFollower) statusJSON(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	st := f.status
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(st)
}

// run follows the file, every interval.
func (f *bosonFollower) run(every time.Duration) {
	for range time.Tick(every) {
		f.check(false)
	}
}

func init() {
	path := strings.TrimSpace(os.Getenv("BOSON_CONFIG"))
	if path == "" {
		return
	}
	f := &bosonFollower{path: path, pol: bosonPol, log: func(format string, args ...interface{}) {
		fmt.Fprintf(os.Stderr, "webircgateway: "+format+"\n", args...)
	}}
	f.check(true)
	every := 5 * time.Second
	if v, err := strconv.Atoi(os.Getenv("BOSON_CONFIG_POLL_SECONDS")); err == nil && v > 0 {
		every = time.Duration(v) * time.Second
	}
	go f.run(every)
	addr := os.Getenv("WEBIRC_INTERNAL_LISTEN")
	if addr == "" {
		addr = ":8081"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/config/status", f.statusJSON)
	go func() {
		if err := http.ListenAndServe(addr, mux); err != nil {
			f.log("internal listener %s: %v", addr, err)
		}
	}()
}
