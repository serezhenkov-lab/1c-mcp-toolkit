// Package resumemeter belongs only to the TASK-102 measurement build.
// Standard delivery never imports it. One instance lives across agent reconnects.
package resumemeter

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"toolkit-proxy/internal/rdpfiles"
)

const (
	SampleSize = 1048591
	SampleSHA  = "220ead32a685a2b111ab89d5f7791654f8a909c97e6cb64ada52082c1efc2c91"
	boundary   = 2 * rdpfiles.ChunkSize
)

type block struct {
	Offset int64 `xml:"offset,attr"`
	Bytes  int   `xml:"bytes,attr"`
	After  bool  `xml:"after,attr"`
}
type trace struct {
	XMLName   xml.Name `xml:"meter"`
	Direction string   `xml:"direction,attr"`
	Tag       string   `xml:"tag,attr"`
	Cut       int64    `xml:"cut,attr"`
	Blocks    []block  `xml:"block"`
	id, owner string
	done      bool
}

type Meter struct {
	mu       sync.Mutex
	out, sum string
	up, down trace
}

func New(send, receive string) (*Meter, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return nil, rdpfiles.ErrDenied
	}
	dir := filepath.Join(base, "Toolkit-XML-102-Meter6")
	if !strings.EqualFold(send, filepath.Join(dir, "Out")) || !strings.EqualFold(receive, filepath.Join(dir, "In")) {
		return nil, rdpfiles.ErrDenied
	}
	return &Meter{out: send, sum: SampleSHA}, nil
}

func (m *Meter) publish(t *trace) error {
	data, err := xml.Marshal(t)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(m.out)
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.OpenFile("meter-"+t.Direction+".xml", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// Handle runs inside the normal authorization and pause checks. Only complete
// data blocks are recorded, never the payload, filenames or raw identifiers.
func (m *Meter) Handle(ctx context.Context, owner string, raw json.RawMessage, store *rdpfiles.Store, disconnect func() error) (json.RawMessage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, _, e := rdpfiles.Inspect(raw)
	if e != nil || len(r.ID) < 10 || (r.Op != "upload" && r.Op != "download") {
		return nil, rdpfiles.ErrDenied
	}
	suffix := r.ID[len(r.ID)-10:] + ".xml"
	if r.Op == "download" && (r.Source == "meter-upload.xml" || r.Source == "meter-download.xml") && r.Target == "Receipt6-"+suffix {
		return store.Handle(ctx, owner, raw)
	}
	if r.Source != "probe.xml" || r.Target != "Meter6-"+suffix {
		return nil, rdpfiles.ErrDenied
	}
	t := &m.up
	if r.Op == "download" {
		t = &m.down
	}
	var q struct {
		Step   string
		Offset int64
		Data   []byte
		File   struct {
			Size   int64
			SHA256 string
		}
	}
	if json.Unmarshal(raw, &q) != nil {
		return nil, rdpfiles.ErrProtocol
	}
	if q.Step != "stat" && (q.File.Size != SampleSize || q.File.SHA256 != m.sum) {
		return nil, rdpfiles.ErrDenied
	}
	if t.id == "" {
		if q.Step != "stat" && q.Step != "begin" {
			return nil, rdpfiles.ErrDenied
		}
		t.id, t.owner, t.Direction, t.Tag = r.ID, owner, r.Op, fmt.Sprintf("%x", sha256.Sum256([]byte(r.ID)))
	}
	if t.id != r.ID || t.owner != owner {
		return nil, rdpfiles.ErrDenied
	}
	// The third get proves that the PC received and persisted two full blocks.
	// No third response is produced on this connection.
	if q.Step == "get" && q.Offset == boundary && t.Cut == 0 && len(t.Blocks) == 2 {
		t.Cut = boundary
		_ = disconnect()
		return nil, rdpfiles.ErrInterrupted
	}
	out, err := store.Handle(ctx, owner, raw)
	if err != nil {
		return nil, err
	}
	var a struct {
		Data   []byte
		Offset int64
		Error  string
		Done   bool
	}
	if json.Unmarshal(out, &a) != nil {
		return nil, rdpfiles.ErrProtocol
	}
	if q.Step == "put" || (q.Step == "get" && len(a.Data) > 0) {
		if len(t.Blocks) >= 64 || t.done {
			return nil, rdpfiles.ErrProtocol
		}
		t.Blocks = append(t.Blocks, block{q.Offset, len(q.Data) + len(a.Data), t.Cut > 0})
	}
	if a.Error != "" {
		return out, nil
	}
	// The second put is persisted, but the caller will lose its acknowledgement.
	if q.Step == "put" && a.Offset == boundary && t.Cut == 0 && len(t.Blocks) == 2 {
		t.Cut = boundary
		_ = disconnect()
		return nil, rdpfiles.ErrInterrupted
	}
	if !t.done && (q.Step == "commit" && a.Done || q.Step == "check" && q.Offset == SampleSize) {
		t.done = true
		if m.publish(t) != nil {
			fmt.Println("TASK-102: meter report unavailable")
		}
	}
	return out, nil
}
