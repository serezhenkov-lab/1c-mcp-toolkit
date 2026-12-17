package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Legacy receipts used a canonical JSON digest. Negotiated receipts bind
// the exact bytes, including any BOM and whitespace, to the durable outcome.
func receiptDigest(body object, raw []byte) (string, error) {
	if v, ok := body["file_ack_version"]; ok {
		if v != json.Number("1") {
			return "", invalid
		}
		sum := sha256.Sum256(raw)
		return "v1:" + base64.StdEncoding.EncodeToString(sum[:]), nil
	}
	canonical, err := json.Marshal(body)
	return digest(canonical), err
}

func (l *lane) checkAck(d evidence, path string) error {
	if err := plain(path, false); err != nil {
		return err
	}
	m, err := readObject(path, 4096)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(d.receipt, "v1:") || m["version"] != json.Number("1") || m["channel"] != l.name || m["session"] != d.sid || m["id"] != d.id || m["sha256"] != d.receipt[3:] {
		return invalid
	}
	return nil
}

// Called after SQLite commit, also when restarting between commit and cleanup.
// The form renames the ack after validation. Never overwrite conflicting evidence.
func (l *lane) acknowledge(d evidence, prefix string) error {
	if !strings.HasPrefix(d.receipt, "v1:") {
		return nil
	}
	// A duplicate late receipt may need a fresh acknowledgement.
	if d.clean {
		if err := requireTransition(l.files.db.Exec("UPDATE file_dispatch SET ack_reaped=0 WHERE channel=? AND session=? AND id=? AND receipt=?", l.name, d.sid, d.id, d.receipt)); err != nil {
			return err
		}
	}
	for _, suffix := range []string{".ack.json", ".ack.received"} {
		if err := l.checkAck(d, prefix+suffix); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	temp, _, err := stageJSON(filepath.Dir(prefix), object{"version": 1, "channel": l.name, "session": d.sid, "id": d.id, "sha256": d.receipt[3:]})
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	return moveRequest(context.Background(), temp, prefix+".ack.json")
}

func (l *lane) reapAck(dir, id string) error {
	var d evidence
	if err := d.scan(l.files.db.QueryRow("SELECT "+fields+" FROM file_dispatch WHERE channel=? AND session=? AND id=?", l.name, filepath.Base(dir), id)); err != nil {
		return err
	}
	if !d.clean {
		return nil
	}
	path := filepath.Join(dir, id+".ack.received")
	if err := l.checkAck(d, path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	// A crash before this update only retains extra evidence.
	return requireTransition(l.files.db.Exec("UPDATE file_dispatch SET ack_reaped=1 WHERE channel=? AND session=? AND id=? AND receipt=? AND cleaned=1", l.name, d.sid, d.id, d.receipt))
}

func advertiseAck(dir, channel string) error {
	path := filepath.Join(dir, "session.json")
	m, err := readObject(path, 4096)
	if err != nil {
		return err
	}
	if m["version"] != json.Number("1") || m["channel"] != channel {
		return invalid
	}
	if version, ok := m["file_ack_version"]; ok {
		if version != json.Number("1") {
			return invalid
		}
		return nil
	}
	m["file_ack_version"] = 1
	return publish(path, m)
}
