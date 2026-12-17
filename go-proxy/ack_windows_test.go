package main

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestDurableAck(t *testing.T) {
	for _, lost := range []bool{false, true} {
		root, l, j := localFixture(t)
		cmd := testRead("ВЫБРАТЬ 1")
		result := sendLocal(t, l, cmd, false)
		markClaim(t, l, cmd.id)
		prefix := filepath.Join(l.directory, cmd.id)
		ack := prefix + ".ack.json"
		raw := []byte(fmt.Sprintf("\xef\xbb\xbf{ \"file_ack_version\":1,\"success\":true,\"id\":%q}\r\n", cmd.id))
		if err := os.WriteFile(prefix+".response.json", raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(ack, 0700); err != nil {
			t.Fatal(err)
		}
		if err := l.reconcile(root, j); err == nil {
			t.Fatal("ack unexpectedly published")
		}
		expect(t, result, "success", true)
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE state='finished' AND cleaned=0", 1)
		if _, err := os.Stat(prefix + ".running"); err != nil {
			t.Fatal(err)
		}
		if lost {
			if err := os.Remove(prefix + ".response.json"); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(ack); err != nil {
			t.Fatal(err)
		}
		restored := newLane(l.name)
		if err := restored.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		m, err := readObject(ack, 4096)
		hash := sha256.Sum256(raw)
		if err != nil || m["id"] != cmd.id || m["sha256"] != base64.StdEncoding.EncodeToString(hash[:]) || m["session"] != filepath.Base(l.directory) || m["channel"] != l.name {
			t.Fatal(m, err)
		}
		if _, err = j.db.Exec("UPDATE file_dispatch SET updated=0"); err != nil {
			t.Fatal(err)
		}
		if _, err = j.sweep(); err != nil {
			t.Fatal(err)
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE cleaned=1 AND ack_reaped=0", 1)
		if err = os.Rename(ack, prefix+".ack.received"); err != nil {
			t.Fatal(err)
		}
		if err = restored.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE ack_reaped=1", 1)
		if files, e := filepath.Glob(prefix + ".*"); e != nil || len(files) != 0 {
			t.Fatal(files, e)
		}
		if err = os.WriteFile(prefix+".response.json", raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err = restored.reconcile(root, j); err != nil {
			t.Fatal(err)
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE ack_reaped=0", 1)
		if err = os.WriteFile(prefix+".response.json", append(raw, ' '), 0600); err != nil {
			t.Fatal(err)
		}
		if err = restored.reconcile(root, j); err == nil {
			t.Fatal("different bytes accepted")
		}
		dispatchCount(t, j, "SELECT count(*) FROM file_dispatch WHERE reason='conflict'", 1)
	}
}

func TestAckRequiresCommit(t *testing.T) {
	root, l, j := localFixture(t)
	cmd := testRead("ВЫБРАТЬ 1")
	result := sendLocal(t, l, cmd, false)
	markClaim(t, l, cmd.id)
	prefix := filepath.Join(l.directory, cmd.id)
	if err := publish(prefix+".response.json", object{"id": cmd.id, "success": true, "file_ack_version": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := j.db.Exec("CREATE TRIGGER reject BEFORE UPDATE ON file_dispatch BEGIN SELECT RAISE(ABORT,'disk failure');END"); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(root, j); err == nil {
		t.Fatal("commit not rejected")
	}
	if _, err := os.Stat(prefix + ".ack.json"); !os.IsNotExist(err) {
		t.Fatal("ack without commit")
	}
	select {
	case <-result:
		t.Fatal("client notified before commit")
	default:
	}
	if _, err := j.db.Exec("DROP TRIGGER reject"); err != nil {
		t.Fatal(err)
	}
	if err := l.reconcile(root, j); err != nil {
		t.Fatal(err)
	}
	expect(t, result, "success", true)
}

func TestUpgradeIdleSession(t *testing.T) {
	_, l, _ := localFixture(t)
	path := filepath.Join(l.directory, "session.json")
	if err := publish(path, object{"channel": l.name, "version": 1}); err != nil {
		t.Fatal(err)
	}
	sendLocal(t, l, testRead("ВЫБРАТЬ 1"), false)
	m, err := readObject(path, 4096)
	if err != nil || m["file_ack_version"] == nil {
		t.Fatal(m, err)
	}
}
