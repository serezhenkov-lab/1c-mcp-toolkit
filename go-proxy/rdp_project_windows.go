package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplaunch"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpproject"
)

// Only the PC-side invocation knows its project directory. A terminal or
// browser cannot submit a path for GoProxy to open. The opaque reference
// never contains the registry, credentials or a channel token.
const harnessPrefix = "harness.v1."
const harnessLimit = 8192

type projectReference struct {
	Directory, Record string
	Snapshot          [32]byte
	Issued            int64
}

// DPAPI scopes the reference to this Windows user. Bind it to this
// connection too. Never fall back to machine scope or a UI prompt.
func projectData(data []byte, terminal, session string, seal bool) ([]byte, error) {
	if len(data) == 0 || len(data) > harnessLimit || !rdplink.ValidName.MatchString(terminal) || !dvcUUID(session) {
		return nil, rdpproject.ErrUnavailable
	}
	scope := []byte("1C-MCP-Toolkit/" + harnessPrefix + terminal + "/" + session)
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	context := windows.DataBlob{Size: uint32(len(scope)), Data: &scope[0]}
	var out windows.DataBlob
	var err error
	if seal {
		err = windows.CryptProtectData(&in, nil, &context, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	} else {
		err = windows.CryptUnprotectData(&in, nil, &context, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out)
	}
	if err != nil || out.Data == nil {
		return nil, rdpproject.ErrUnavailable
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	if out.Size == 0 || out.Size > harnessLimit {
		return nil, rdpproject.ErrUnavailable
	}
	b := unsafe.Slice(out.Data, out.Size)
	defer clear(b)
	return append([]byte(nil), b...), nil
}

// Called by the local client in its own working directory. No configuration,
// terminal profile or server-wide selected database is created or changed.
func localProject(args []string, out io.Writer) error {
	if rdpenv.Dev || len(args) < 2 || len(args) > 3 || len(args) == 3 && (args[2] == "" || !selectedText(args[2])) {
		return rdpproject.ErrUnavailable
	}
	dir, err := os.Getwd()
	if err != nil || !localProjectDir(dir) {
		return rdpproject.ErrUnavailable
	}
	reg, err := rdpproject.Read(dir)
	if err != nil {
		return err
	}
	var database, branch string
	if len(args) == 3 {
		database = args[2]
	} else {
		branch = rdpproject.Branch(dir)
	}
	db, err := reg.Select(database, branch)
	if err != nil {
		return err
	}
	if !selectedText(db.ID) || db.Toolkit.Terminal != "" && db.Toolkit.Terminal != args[0] {
		return rdpproject.ErrMismatch
	}
	raw, err := json.Marshal(projectReference{dir, db.ID, reg.Snapshot(), time.Now().Unix()})
	if err != nil {
		return rdpproject.ErrUnavailable
	}
	defer clear(raw)
	sealed, err := projectData(raw, args[0], args[1], true)
	if err != nil {
		return err
	}
	handle := harnessPrefix + base64.RawURLEncoding.EncodeToString(sealed)
	if len(handle) > harnessLimit {
		return rdpproject.ErrUnavailable
	}
	_, err = fmt.Fprintln(out, handle)
	return err
}

func (t *agentTerminal) launchProject(a agentArgs) (*ownerSelection, error) {
	if rdpenv.Dev || t.managed == nil || !strings.HasPrefix(a.Project, harnessPrefix) || len(a.Project) > harnessLimit {
		return nil, rdpproject.ErrUnavailable
	}
	encoded := a.Project[len(harnessPrefix):]
	b, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || strings.ContainsAny(encoded, "\r\n") {
		return nil, rdpproject.ErrUnavailable
	}
	raw, err := projectData(b, t.name, a.Session, false)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	var ref projectReference
	now := time.Now().Unix()
	if json.Unmarshal(raw, &ref) != nil || ref.Issued > now || ref.Issued < now-300 ||
		ref.Record == "" || !t.allowProject(ref.Directory) {
		return nil, rdpproject.ErrUnavailable
	}
	return &ownerSelection{handle: a.Project, dir: ref.Directory, record: ref.Record, session: a.Session, snapshot: ref.Snapshot}, nil
}

func (t *agentTerminal) matchProject(s *agentSession, p *ownerSelection, registry rdpproject.Registry, c rdplaunch.Catalog, q rdplaunch.Request) error {
	p.registration = q.ID
	p.grant = agentProbe{Target: q.Target, LoginHash: selectedLogin(q.User)}
	if q.Channel == "" {
		return nil
	}
	for _, reg := range c.Databases {
		if reg.ID == q.ID && reg.Target == q.Target && databaseID.MatchString(reg.Location) {
			p.location = reg.Location
		}
	}
	// A caller may not associate another record or login with this channel.
	for _, other := range registry.Databases {
		if other.ID != p.record && strings.EqualFold(other.Toolkit.Channel, q.Channel) &&
			(other.Toolkit.Terminal == "" || other.Toolkit.Terminal == t.name) {
			return rdpproject.ErrRoute
		}
	}
	h := t.hub.dvc
	if h == nil || h.monitor == nil {
		return rdpproject.ErrRoute
	}
	var err error
	p.route, p.grant, err = h.monitor.selectedChannel(t, s, p)
	if err != nil {
		return err
	}
	if prior, ok := t.options().Probes[q.Channel]; ok && (p.route == nil || prior != p.grant) {
		return rdpproject.ErrMismatch
	}
	return nil
}
