package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"

	"toolkit-proxy/internal/rdpdesktop"
	"toolkit-proxy/internal/rdpenv"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpterminal"
)

type desktop struct {
	pairing  bool
	profile  *rdplink.Profile
	dial     func(context.Context) (net.Conn, error)
	mu       sync.Mutex
	stop     context.CancelFunc
	wg       sync.WaitGroup
	service  *rdpterminal.Service
	streamMu sync.Mutex
	revoked  bool
	paused   atomic.Bool
	active   atomic.Bool
	info     atomic.Value
}

const trayHint = "Ищите значок агента у часов или под стрелкой «Показать скрытые значки».\n" +
	"Обычно это белая буква T на синем фоне. При наведении появится «Toolkit RDP" + rdpenv.Suffix + "».\n" +
	"Щёлкните значок правой кнопкой мыши и выберите «Пауза» или «Выход».\n" +
	"На паузе значок станет жёлтым. Для продолжения выберите «Возобновить».\n" +
	"Доверенный ПК может запросить разовый снимок, в том числе всего рабочего стола RDP. Пауза останавливает доступ.\n" +
	"Пока агент работает, оставьте это окно открытым."

func runDesktop(parent context.Context, p *rdplink.Profile, showHint, pair bool) error {
	ctx, cancel := context.WithCancel(parent)
	d := &desktop{profile: p, dial: rdpdesktop.Dial, pairing: pair}
	d.info.Store("Ожидание запуска")
	err := rdpdesktop.RunWithDetails(ctx, func(e rdpdesktop.Event) {
		var mode uint32
		if showHint && e == rdpdesktop.Ready && windows.GetConsoleMode(windows.Handle(os.Stdout.Fd()), &mode) == nil {
			fmt.Println(trayHint)
		}
		d.event(ctx, e)
	}, d.status, d.reviews, pair)
	cancel()
	d.wg.Wait()
	if d.service != nil {
		d.service.Close()
	}
	return err
}
func (d *desktop) reviews() ([]rdpdesktop.ReviewChoice, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.revoked || d.service == nil {
		return nil, rdplink.ErrDenied
	}
	p, e := d.profile.Peer("pc")
	if e != nil {
		return nil, rdplink.ErrDenied
	}
	service := d.service
	rows, e := service.Unknown(p)
	if e != nil {
		return nil, e
	}
	out := make([]rdpdesktop.ReviewChoice, 0, len(rows))
	for _, row := range rows {
		out = append(out, rdpdesktop.ReviewChoice{ID: row.ID, Kind: row.Kind, Confirm: func() error {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.revoked || d.service != service {
				return rdplink.ErrDenied
			}
			return service.ConfirmReview(p, row)
		}})
	}
	return out, nil
}
func (d *desktop) status() string {
	state := "Нет связи с GoProxy"
	if d.active.Load() {
		state = "Есть связь с GoProxy"
	}
	if d.paused.Load() {
		state = "На паузе"
	}
	return "Toolkit RDP" + rdpenv.Suffix + " · " + state + "\n" + d.info.Load().(string)
}

func (d *desktop) event(ctx context.Context, e rdpdesktop.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch e {
	case rdpdesktop.Ready:
		if d.pairing {
			var pairing context.Context
			pairing, d.stop = context.WithCancel(ctx)
			d.wg.Go(func() { d.streamMu.Lock(); defer d.streamMu.Unlock(); d.beginPair(pairing) })
			return
		}
		// The tray owns the per-logon mutex before recovery starts.
		s, err := rdpterminal.Open(d.profile, &d.paused)
		if err != nil {
			d.info.Store("Проверьте политику, корни и журнал. Запуск запрещён.")
			return
		}
		d.service = s
		fallthrough
	case rdpdesktop.Reconnected:
		if d.service == nil || d.revoked {
			return
		}
		if d.stop != nil {
			d.stop()
		}
		connection, cancel := context.WithCancel(ctx)
		d.stop = cancel
		d.wg.Go(func() {
			d.streamMu.Lock()
			defer d.streamMu.Unlock()
			d.loop(connection)
		})
	case rdpdesktop.Pause, rdpdesktop.Resume:
		if d.pairing && e == rdpdesktop.Pause && d.stop != nil {
			d.stop()
		}
		d.paused.Store(d.revoked || e == rdpdesktop.Pause)
		if e == rdpdesktop.Pause && d.service != nil {
			d.service.InterruptScreens()
		}
	case rdpdesktop.Revoke, rdpdesktop.Disconnected, rdpdesktop.Exit:
		if d.stop != nil {
			d.stop()
		}
		if e == rdpdesktop.Revoke {
			d.revoked = true
			d.paused.Store(true)
			if revokeLocal(d.profile) != nil {
				d.info.Store("Проверьте отзыв доверия. Приём запрещён.")
			} else {
				d.info.Store("Доверие отозвано. После новой привязки перезапустите агент.")
			}
		}
	case rdpdesktop.Review:
		if d.service == nil || d.revoked {
			return
		}
		if p, err := d.profile.Peer("pc"); err == nil {
			d.info.Store(d.service.Details(p))
		} else {
			d.info.Store("Привязка ПК не подтверждена")
		}
	}
}

func (d *desktop) loop(ctx context.Context) {
	for ctx.Err() == nil {
		p, e := d.profile.Peer("pc")
		if e == nil {
			d.info.Store(d.service.Details(p))
			d.connect(ctx, p)
		} else {
			d.info.Store("Привязка ПК не подтверждена")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}
func (d *desktop) connect(ctx context.Context, p *rdplink.Peer) {
	attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, e := d.dial(attempt)
	if e != nil {
		return
	}
	defer raw.Close()
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	secure, e := d.profile.ConnectTLS(attempt, raw, p)
	if e != nil || ctx.Err() != nil {
		return
	}
	cancel()
	d.info.Store("Сверяю доступ с GoProxy…")
	defer d.active.Store(false)
	// Enforce a local revocation even if the proxy stops sending traffic.
	watch, end := context.WithCancel(ctx)
	finished := make(chan struct{})
	defer func() { end(); <-finished }()
	go func() {
		defer close(finished)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-ticker.C:
				if !p.Trusted() {
					raw.Close()
					return
				}
				if d.active.Load() {
					d.info.Store(d.service.Details(p))
				}
			}
		}
	}()
	ready := func() {
		d.active.Store(true)
		d.info.Store(d.service.Details(p))
	}
	if err := d.service.ServeWithReady(ctx, secure, p, ready); err != nil && ctx.Err() == nil {
		if !d.active.Load() {
			d.info.Store("Доступ не подтверждён. Проверьте связь, версии и согласие на переход в мастере и в GoProxy.")
		} else {
			d.info.Store(fmt.Sprintf("Связь прервана. ПК %s", p.Fingerprint[:12]))
		}
	}
}
