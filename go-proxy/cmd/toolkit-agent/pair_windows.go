package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

// Keep the old settings for reconciliation, but never let an old bundle
// follow a new PC. Leave manually configured legacy policies untouched.
func revokeLocal(p *rdplink.Profile) error {
	if p.PC {
		return rdplink.ErrDenied
	}
	var old rdpterminal.Policy
	peer, err := p.Peer("pc")
	managed := err == nil && p.LoadPolicy(&old) == nil && old.ConfirmedPair == peer.PairID()
	var pendingErr error
	if hasPending(p) {
		pendingErr = os.Remove(pendingPath(p))
	}
	if err := p.Revoke("pc"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(err, pendingErr)
	}
	if managed {
		return errors.Join(pendingErr, os.Rename(filepath.Join(p.Dir, "policy.json"), filepath.Join(p.Dir, "revoked-"+rand.Text()+".json")))
	}
	return pendingErr
}

// Only public identities survive the last acknowledgement. The marker
// gates normal start, including after a crash between trust and policy.
type pendingPair struct {
	Name     string
	PC       []byte
	Terminal string
}

func pendingPath(p *rdplink.Profile) string { return filepath.Join(p.Dir, "pending-pair.json") }
func hasPending(p *rdplink.Profile) bool {
	_, e := os.Lstat(pendingPath(p))
	return !errors.Is(e, os.ErrNotExist)
}
func loadPending(p *rdplink.Profile) (pendingPair, error) {
	path := pendingPath(p)
	fi, e := os.Lstat(path)
	if e != nil || !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return pendingPair{}, rdplink.ErrProfile
	}
	b, e := os.ReadFile(path)
	var pending pendingPair
	if e != nil || rdplink.Decode(b, &pending) != nil || pending.Terminal != rdplink.Fingerprint(p.DER()) || !rdplink.ValidName.MatchString(pending.Name) {
		return pendingPair{}, rdplink.ErrProfile
	}
	return pending, nil
}
func (d *desktop) stagePair(ctx context.Context, name string, der []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil || d.revoked || d.paused.Load() {
		return rdplink.ErrDenied
	}
	b, e := json.Marshal(pendingPair{name, der, rdplink.Fingerprint(d.profile.DER())})
	if e != nil {
		return e
	}
	f, e := os.OpenFile(pendingPath(d.profile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return rdplink.ErrProfile
	}
	_, e = f.Write(b)
	return errors.Join(e, f.Sync(), f.Close())
}
func (d *desktop) activatePair(ctx context.Context) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ctx.Err() != nil || d.revoked || d.paused.Load() {
		return rdplink.ErrDenied
	}
	p := d.profile
	item, e := loadPending(p)
	if e != nil {
		return e
	}
	fp := rdplink.Fingerprint(item.PC)
	peer, e := p.Peer("pc")
	if e != nil {
		if e = p.Trust("pc", base64.StdEncoding.EncodeToString(item.PC), fp); e != nil {
			return e
		}
		peer, e = p.Peer("pc")
	}
	if e != nil || peer.Fingerprint != fp || rdpterminal.InstallConfirmedPolicy(p, peer) != nil {
		return rdplink.ErrProfile
	}
	if os.Remove(pendingPath(p)) != nil {
		return rdplink.ErrProfile
	}
	d.service, e = rdpterminal.Open(p, &d.paused)
	if e == nil {
		d.pairing = false
	}
	return e
}

func (d *desktop) exchange(ctx context.Context, recovery bool) error {
	p := d.profile
	var saved pendingPair
	var e error
	if recovery {
		if saved, e = loadPending(p); e != nil {
			return e
		}
	} else {
		for _, name := range []string{"peer-pc.json", "policy.json"} {
			if _, e = os.Lstat(filepath.Join(p.Dir, name)); !errors.Is(e, os.ErrNotExist) {
				return rdplink.ErrConflict
			}
		}
	}
	attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, e := d.dial(attempt)
	if e != nil {
		return rdplink.ErrLost
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	inv, e := rdplink.NewInvitation()
	if e != nil {
		return rdplink.ErrDenied
	}
	pair, e := p.OpenPair(attempt, raw, inv, recovery)
	if e != nil {
		return e
	}
	if recovery {
		return pair.CheckSaved(saved.Name, saved.PC)
	}
	label, code := inv.Display()
	d.info.Store("В GoProxy откройте «Каналы» и выберите «Подключить терминал».\nМетка " + label + "     Код " + code + "\nКод действует до " + pair.Until().Format("15:04:05") + ". Не передавайте его другим людям.\nЧтобы отменить подключение, выберите «Пауза» или «Выход» в трее.")
	return pair.Invite(ctx, inv, func(name string, der []byte) error { return d.stagePair(ctx, name, der) })
}

func (d *desktop) beginPair(ctx context.Context) {
	// The tray instance lock is held. A reconnect never creates a fresh code.
	d.info.Store("Проверяю подключение к GoProxy…")
	recovering := hasPending(d.profile)
	err := d.exchange(ctx, recovering)
	d.info.Store("Сверяю результат привязки…")
	if errors.Is(err, rdplink.ErrUncertain) && ctx.Err() == nil {
		err = d.exchange(ctx, true)
	}
	if err == nil {
		err = d.activatePair(ctx)
	}
	if err != nil {
		message := "Не удалось подключить терминал. Проверьте версию GoProxy и связь. Для нового кода снова откройте мастер."
		if errors.Is(err, rdplink.ErrConflict) {
			message = "Пара не сохранена. Проверьте имя, прежние привязки и настройки доступа."
			if _, e := os.Lstat(filepath.Join(d.profile.Dir, "peer-pc.json")); errors.Is(e, os.ErrNotExist) && hasPending(d.profile) {
				_ = os.Remove(pendingPath(d.profile))
			}
		} else if errors.Is(err, rdplink.ErrExpired) {
			message = "Приглашение закрыто. Для нового кода снова откройте мастер."
		} else if hasPending(d.profile) {
			message = "Нет подтверждения привязки. При следующем запуске агент проверит её без выдачи нового кода."
		}
		d.info.Store(message)
		return
	}
	d.loop(ctx)
}
