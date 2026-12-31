package main

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// A refusal is never part of the MCP status or the peer's wire error.
// Keep at most one recent observation per visible name in this profile.
const refusalTTL = 5 * time.Minute

type dvcDenial struct {
	originalAttempt              string
	challenge                    string
	at                           time.Time
	stage, reason, attempt       string
	oldDB, transport             string
	id                           databaseIdentity
	plugin                       pluginTag
	binding, principal, instance string
}

func refusalAdvice(reason string) (string, string) {
	switch reason {
	case "database_mismatch":
		return reason, "База отличается от сохранённой. Обычный сброс сохранит привязку. Сверьте обе базы."
	case "channel_busy":
		return reason, "Канал занят. Проверьте активные формы и дождитесь окончания обмена."
	case "peer_mismatch", "stale_attempt":
		return reason, "Не совпала сторона RDP или попытка устарела. Проверьте профиль, пользователя и сеанс RDP."
	case "protocol_error", "incompatible_version", "missing_capability", "limits_mismatch", "tool_unavailable":
		return reason, "Ошибка протокола. Сверьте версии Toolkit, компоненты и GoProxy."
	case "database_location_conflict":
		return reason, "Адрес базы изменился. Проверьте, не открыта ли копия."
	case "channel_obsolete", "channel_conflict", "binding_conflict":
		return reason, "Конфликт регистрации. Проверьте написание имени и привязку канала."
	case "registration_limit":
		return reason, "Достигнут лимит регистраций. Проверьте список каналов."
	case "storage_unavailable", "registration_unavailable":
		return reason, "Проверьте доступность журналов и свободное место."
	case "reconciliation_required":
		return reason, "Сверьте исход переданной команды в 1С. Не повторяйте её до сверки."
	default:
		return "unknown", "Недостаточно сведений о причине отказа. Сверьте журналы и версии перед повторным подключением."
	}
}

func (h *dvcHub) rejectHello(m dvcHello, reason string) {
	h.router.Lock()
	defer h.router.Unlock()
	if reason == "access_denied" {
		reason = "protocol_error" // invalid Hello fields, no authenticated identity
	}
	h.recordRefusal(m, databaseIdentity{}, nil, "hello", reason)
}

// Caller holds router. Registration also holds registry.mu.
func (h *dvcHub) recordRefusal(m dvcHello, id databaseIdentity, s *dvcSession, stage, reason string) {
	if h.monitor == nil || !validChannel.MatchString(m.Channel) {
		return
	}
	key := strings.ToLower(m.Channel)
	if _, held := h.reservations[key]; held {
		return
	}
	f := dvcDenial{at: time.Now(), stage: stage, id: id}
	f.reason, _ = refusalAdvice(reason)
	if dvcUUID(m.Attempt) {
		f.originalAttempt = m.Attempt
		f.attempt = m.Attempt[:8]
	}
	if r := h.routes[key]; r != nil && r.name == m.Channel {
		f.oldDB, f.transport = r.db, "rdp_dvc"
	} else if s != nil && h.registry != nil {
		b := h.registry.bindings[key]
		if b.name == m.Channel && b.file && b.database != "" && !h.registry.disabled(m.Channel) {
			f.oldDB, f.transport = b.database, "file"
			if _, ok := h.monitor.visible()[m.Channel]; !ok {
				h.monitor.includeChannel(m.Channel, true)
			}
		}
	}
	if _, ok := h.monitor.visible()[m.Channel]; !ok {
		return
	}
	if s != nil && s.plugin != (pluginTag{}) {
		f.plugin, f.binding, f.principal, f.instance = s.plugin, m.Binding, m.Principal, m.Instance
		if f.reason == "database_mismatch" && f.oldDB != "" && m.Proof == "" && m.Resume != nil && !*m.Resume &&
			slices.Contains(m.Caps, rebindCap) && h.monitor.canManage() && h.rebindVisible(m.Channel) {
			f.challenge = uuid.NewString()
			s.challenge = f.challenge
		}
	}
	if h.refusals == nil {
		h.refusals = make(map[string]dvcDenial)
	}
	if _, ok := h.refusals[key]; !ok && len(h.refusals) >= maxBindings {
		var oldest string
		for k, prev := range h.refusals {
			if _, held := h.reserved(k, f.at); held {
				continue
			}
			if oldest == "" || prev.at.Before(h.refusals[oldest].at) {
				oldest = k
			}
		}
		if oldest == "" {
			if s != nil {
				s.challenge = ""
			}
			return
		}
		delete(h.refusals, oldest)
	}
	h.refusals[key] = f
}

func maskedDB(id string) string {
	if id == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", sum[:6])
}

func (f dvcDenial) view() object {
	reason, advice := refusalAdvice(f.reason)
	return object{"at": f.at.UTC(), "stage": f.stage, "reason": reason, "hint": advice, "attempt": f.attempt,
		"previous": maskedDB(f.oldDB), "requested": maskedDB(f.id.id), "transport": f.transport,
		"possible_bsp": f.oldDB != "" && f.id.source == "bsp" && f.oldDB == f.id.location}
}

func (h *dvcHub) describeRefusals(rows []object, now time.Time) {
	if h.registry != nil {
		h.registry.mu.Lock()
		defer h.registry.mu.Unlock()
	}
	h.router.Lock()
	defer h.router.Unlock()
	scope := h.monitor.visible()
	for _, row := range rows {
		name, _ := row["name"].(string)
		key := strings.ToLower(name)
		f, ok := h.refusals[key]
		if !ok {
			continue
		}
		if now.Sub(f.at) >= refusalTTL {
			delete(h.refusals, key)
			delete(h.reservations, key)
			continue
		}
		if info, ok := scope[name]; !ok || info.obsolete {
			continue
		}
		v := f.view()
		if f.reason == "database_mismatch" && h.monitor.canManage() && h.rebindVisible(name) {
			if _, ok := h.reserved(key, now); ok {
				row["rebind_waiting"] = true
			} else if _, why := h.rebindState(name, now); why != "" {
				v["blocked"] = why
			} else {
				row["can_rebind"] = true
			}
		}
		if f.plugin != (pluginTag{}) && f.reason == "database_mismatch" {
			var alternatives []string
			for other, info := range scope {
				if info.obsolete || other == name {
					continue
				}
				match := info.dvc != nil && info.dvc.db == f.id.id
				if info.dvc == nil && h.registry != nil {
					b := h.registry.bindings[strings.ToLower(other)]
					match = b.name == other && b.database == f.id.id
				}
				if match {
					alternatives = append(alternatives, other)
				}
			}
			sort.Strings(alternatives)
			if len(alternatives) > 0 {
				v["alternatives"] = alternatives
			}
		}
		row["dvc_refusal"] = v
	}
}

func (h *dvcHub) offlineRefusal(name string, now time.Time) bool {
	if h == nil {
		return false
	}
	h.router.Lock()
	defer h.router.Unlock()
	f, ok := h.refusals[strings.ToLower(name)]
	return ok && now.Sub(f.at) < refusalTTL
}
