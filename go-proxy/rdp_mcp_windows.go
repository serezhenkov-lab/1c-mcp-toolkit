package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"toolkit-proxy/internal/rdpfiles"
	"toolkit-proxy/internal/rdplink"
	"toolkit-proxy/internal/rdpops"
	"toolkit-proxy/internal/rdpreport"
	"toolkit-proxy/internal/rdpterminal"
)

type agentTool struct {
	name, description  string
	required, optional string
}

var agentTools = map[string]agentTool{
	"type_test_digits": {"rdp_type_test_digits", "Только Dev. Ввести фиксированный образец одним пакетом в редактор второй строки тестовой формы собственного запуска Toolkit. Клиентский адаптер подтверждает строку целиком. При unknown не повторять.", "session request_id launch_id target expected", ""},
	"open_test_form":   {"rdp_open_test_form", "Стенд разработки. Открыть отдельную тестовую форму агента. Используйте полученный launch_id для разрешённых действий.", "session request_id target expected", ""},
	"select_test_item": {"rdp_select_test_item", "Выбрать второй пункт только в списке тестовой формы агента. При unknown проверить статус по ID, не повторять действие.", "session request_id launch_id target expected", ""},
	"fill_test_field":  {"rdp_fill_test_field", "Установить фиксированный образец только в пустом тестовом поле агента. При unknown проверить статус по ID, не повторять действие.", "session request_id launch_id target expected", ""},
	"screenshot":       {"rdp_screenshot", "Один PNG без переключения окон. window и dialog требуют launch_id запуска 1С агентом. desktop передаёт всё видимое содержимое рабочего стола RDP, включая другие приложения. Повтор ID возвращает только состояние.", "session request_id mode", "launch_id"},
	"check_dbgs":       {"rdp_check_dbgs", "Сверить два файла платформы и порт dbgs из настроек владельца. absent означает отсутствие слушателя IPv4 в момент проверки. Программы не запускаются.", "session", ""},
	"workspace_status": {"rdp_workspace_status", "Доступное место в байтах для приёма и выдачи файлов. При complete=false одно из измерений недоступно.", "session", ""},
	"find_files":       {"rdp_find_files", "Найти XML, CSV и ZIP в receive с SHA-256. Вложенные папки разделяются /. Проверьте complete.", "session", "folder contains"},
	"copy_file":        {"rdp_copy_file", "Скопировать один проверенный файл из receive в send без замены. В files передайте name и sha256 из поиска.", "session request_id files target", ""},
	"move_file":        {"rdp_move_file", "Перенести один проверенный файл из receive в send. При copy_only сохранены обе копии.", "session request_id files target", ""},
	"archive_files":    {"rdp_archive_files", "Получить ZIP в send из явного списка файлов receive с SHA-256. Сохраняет вложенные имена.", "session request_id files target", ""},
	"status":           {"rdp_status", "Состояние доверенного терминала, доступные сеансы и новый ключ запроса UUIDv7. Используйте явный session в каждом действии.", "", ""},
	"task_status":      {"rdp_task_status", "С актуальным session сверить исход без повтора. Для запуска 1С или встроенного отчёта wait_ms (1–5000) ограничивает ожидание окна, диалога, готовности Toolkit или завершения. Истечение срока не останавливает процесс.", "request_id", "session wait_ms"},
	"list_1c":          {"rdp_list_1c", "Зарегистрированные базы и версии платформы терминала. Для разового запуска используйте registration.", "session", ""},
	"start_1c":         {"rdp_start_1c", "Открыть Предприятие или Конфигуратор. Передайте registration либо project из локального запуска toolkit-proxy -rdp-project в каталоге Harness. Прежние имена проектов поддерживаются.", "session request_id mode", "project database registration version client"},
	"ensure_toolkit":   {"rdp_ensure_toolkit", "Проверить привязку Toolkit или открыть доверенную EPF и дождаться проверки. Без выполнения произвольного кода.", "session request_id", "project database registration version client channel"},
	"list_tasks":       {"rdp_list_tasks", "Получить доступные версии и поля отчётов. Обязательны поля без default. Условия запуска зависят от сеанса.", "session", ""},
	"run_task":         {"rdp_run_task", "Для встроенного отчёта передайте task и count. Для зарегистрированного — task, version и parameters из rdp_list_tasks. Результат проверяйте через rdp_task_status.", "session request_id task", "count version parameters"},
	"list_processes":   {"rdp_list_processes", "Показать только собственные запуски агента в текущем сеансе.", "session", ""},
	"stop_process":     {"rdp_stop_process", "Запросить штатную остановку собственного демонстрационного отчёта. Не закрывает 1С.", "session request_id launch_id", ""},
	"list":             {"rdp_list_files", "Показать имена и размеры файлов в разрешённой папке терминала send, receive или logs.", "session root", "offset limit"},
	"read":             {"rdp_read_file", "Прочитать ограниченный фрагмент разрешённого текстового журнала в logs.", "session source", "offset limit"},
	"upload":           {"rdp_upload", "Передать файл из send на ПК в receive терминала без перезаписи. Дождитесь rdp_task_status. Повторяйте только с исходным request_id.", "session request_id source target", ""},
	"download":         {"rdp_download", "Получить файл из send терминала в receive на ПК без перезаписи. Повторяйте только с исходным request_id.", "session request_id source target", ""},
}

func (def agentTool) schema() object {
	props := object{}
	for _, name := range strings.Fields(def.required + " " + def.optional) {
		switch name {
		case "files":
			n := 1
			if def.name == "rdp_archive_files" {
				n = 64
			}
			props[name] = object{"type": "array", "minItems": 1, "maxItems": n, "items": object{"type": "object", "additionalProperties": false, "required": []string{"name", "sha256"}, "properties": object{"name": object{"type": "string", "maxLength": 240}, "sha256": object{"type": "string", "pattern": "^[a-f0-9]{64}$"}}}}
		case "count":
			props[name] = object{"type": "integer", "minimum": 1, "maximum": 30}
		case "wait_ms":
			props[name] = object{"type": "integer", "minimum": 1, "maximum": 5000}
		case "client":
			props[name] = object{"type": "string", "enum": []string{"1cv8", "1cv8c"}}
		case "mode":
			if def.name == "rdp_screenshot" {
				props[name] = object{"type": "string", "enum": []string{"desktop", "dialog", "window"}}
				break
			}
			props[name] = object{"type": "string", "enum": []string{"enterprise", "designer"}}
		case "task":
			props[name] = object{"type": "string", "pattern": "^[a-z][a-z0-9_]{0,31}$"}
		case "parameters":
			props[name] = object{"type": "object", "maxProperties": 3, "additionalProperties": object{"type": []string{"string", "integer", "boolean"}}}
		case "offset", "limit":
			props[name] = object{"type": "integer", "minimum": 0}
		case "root":
			props[name] = object{"type": "string", "enum": []string{"send", "receive", "logs"}}
		case "project":
			props[name] = object{"type": "string", "minLength": 1, "maxLength": harnessLimit}
		case "request_id", "session":
			props[name] = object{"type": "string", "format": "uuid"}
		default:
			props[name] = object{"type": "string", "minLength": 1, "maxLength": 255}
		}
	}
	schema := object{"type": "object", "properties": props, "required": strings.Fields(def.required), "additionalProperties": false}
	if m := strings.TrimPrefix(def.name, "rdp_"); rdplink.FormMethod(m) {
		target, expected := rdpterminal.FormBinding(m)
		props["target"] = object{"type": "string", "enum": []string{target}}
		props["expected"] = object{"type": "string", "enum": []string{expected}}
	}
	if def.name == "rdp_screenshot" {
		schema["oneOf"] = []object{{"properties": object{"mode": object{"const": "desktop"}}, "not": object{"required": []string{"launch_id"}}}, {"properties": object{"mode": object{"enum": []string{"window", "dialog"}}}, "required": []string{"launch_id"}}}
	}
	if def.name == "rdp_task_status" {
		schema["dependentRequired"] = object{"wait_ms": []string{"session"}}
	}
	if def.name == "rdp_run_task" {
		schema["oneOf"] = []object{
			{"required": []string{"count"}, "properties": object{"task": object{"enum": []string{"demo_bat", "demo_powershell"}}}, "not": object{"anyOf": []object{{"required": []string{"version"}}, {"required": []string{"parameters"}}}}},
			{"required": []string{"version", "parameters"}, "not": object{"anyOf": []object{{"required": []string{"count"}}, {"properties": object{"task": object{"enum": []string{"demo_bat", "demo_powershell"}}}}}}},
		}
	}
	return schema
}
func (t *agentTerminal) server() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "toolkit-rdp", Version: proxyVersion}, nil)
	for method, def := range agentTools {
		if !t.has(method) {
			continue
		}
		schema := def.schema()
		if method == "ensure_toolkit" && t.has("debug_toolkit") {
			schema["properties"].(object)["dbgs"] = object{"type": "boolean"}
			def.description += " Параметр dbgs=true запускает собственный сервер отладки для записи проекта."
		}
		if method == "run_task" && !t.has("run_report") {
			// A peer without registered actions must not advertise that call form.
			delete(schema, "oneOf")
			fields := schema["properties"].(object)
			delete(fields, "version")
			delete(fields, "parameters")
			fields["task"] = object{"type": "string", "enum": []string{"demo_bat", "demo_powershell"}}
			schema["required"] = []string{"session", "request_id", "task", "count"}
			def.description = "Запустить встроенный отчёт. Число строк 1–30."
		}
		srv.AddTool(&mcp.Tool{Name: def.name, Description: def.description, InputSchema: schema}, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var img []byte
			out := t.invokeWithImage(ctx, method, r.Params.Arguments, &img)
			if len(img) > 0 && out["success"] == true {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.ImageContent{Data: img, MIMEType: "image/png"}}, StructuredContent: out}, nil
			}
			return asMCP(def.name, out)
		})
	}
	return srv
}

type agentArgs struct {
	Debug        bool                       `json:"dbgs"`
	Files        []rdpfiles.Selection       `json:"files"`
	Folder       string                     `json:"folder"`
	Contains     string                     `json:"contains"`
	Parameters   map[string]json.RawMessage `json:"parameters"`
	Project      string                     `json:"project"`
	Database     string                     `json:"database"`
	Registration string                     `json:"registration"`
	Version      string                     `json:"version"`
	Client       string                     `json:"client"`
	Mode         string                     `json:"mode"`
	Channel      string                     `json:"channel"`
	Task         string                     `json:"task"`
	Count        int                        `json:"count"`
	WaitMS       int                        `json:"wait_ms"`
	Expected     string                     `json:"expected"`
	LaunchID     string                     `json:"launch_id"`
	Session      string                     `json:"session"`
	ID           string                     `json:"request_id"`
	Source       string                     `json:"source"`
	Target       string                     `json:"target"`
	Root         string                     `json:"root"`
	Offset       int64                      `json:"offset"`
	Limit        int                        `json:"limit"`
}

func (def agentTool) parse(raw json.RawMessage) (agentArgs, bool) {
	var a agentArgs
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	var fields object
	if !dvcJSON(raw) || dvcDecode(raw, &fields) != nil || dvcDecode(raw, &a) != nil {
		return a, false
	}
	required, optional := strings.Fields(def.required), strings.Fields(def.optional)
	if def.name == "rdp_ensure_toolkit" {
		optional = append(optional, "dbgs")
	}
	for k, v := range fields {
		if v == nil || !slices.Contains(required, k) && !slices.Contains(optional, k) {
			return a, false
		}
	}
	for _, k := range required {
		if k == "files" {
			if len(a.Files) == 0 || len(a.Files) > 64 {
				return a, false
			}
			continue
		}
		if k == "count" {
			if a.Count < 1 || a.Count > 30 {
				return a, false
			}
			continue
		}
		v, ok := fields[k].(string)
		if !ok || v == "" || len(v) > 255 {
			return a, false
		}
	}
	if def.name == "rdp_run_task" {
		_, count := fields["count"]
		_, version := fields["version"]
		_, params := fields["parameters"]
		if a.Task == "demo_bat" || a.Task == "demo_powershell" {
			if !count || version || params || a.Count < 1 || a.Count > 30 {
				return a, false
			}
		} else if count || !version || !params || !rdpreport.ValidID(a.Task) || !rdpreport.ValidVersion(a.Version) || len(a.Parameters) > 3 {
			return a, false
		}
	}
	if def.name == "rdp_screenshot" {
		_, present := fields["launch_id"]
		if !(a.Mode == "desktop" && !present || (a.Mode == "window" || a.Mode == "dialog") && rdpops.ValidID(a.LaunchID)) {
			return a, false
		}
	}
	if _, wait := fields["wait_ms"]; wait && (a.WaitMS < 1 || a.WaitMS > 5000 || a.Session == "") {
		return a, false
	}
	if a.ID != "" && !rdpops.ValidID(a.ID) {
		return a, false
	}
	return a, true
}
func (t *agentTerminal) invoke(ctx context.Context, method string, raw json.RawMessage) (out object) {
	return t.invokeWithImage(ctx, method, raw, nil)
}
func (t *agentTerminal) invokeWithImage(ctx context.Context, method string, raw json.RawMessage, image *[]byte) (out object) {
	t.hub.life.RLock()
	defer t.hub.life.RUnlock()
	t.calls.RLock()
	defer t.calls.RUnlock()
	if !t.authorized() {
		return failure("access_denied")
	}
	def, exists := agentTools[method]
	if !exists || !slices.Contains(t.caps, method) {
		return failure("not_allowed")
	}
	begin := time.Now()
	args, ok := def.parse(raw)
	if t.hub.observe != nil {
		defer func() {
			state := "rejected"
			if out["success"] == true {
				state = "succeeded"
				if v, ok := out["state"].(string); ok {
					state = v
				}
			}
			id := ""
			if ok && rdpops.ValidID(args.ID) {
				id = args.ID
			}
			t.hub.observe(t.name, def.name, id, state, time.Since(begin))
		}()
	}
	if !ok {
		return failure("invalid_params")
	}
	switch method {
	case "status":
		return t.status()
	case "task_status":
		if args.WaitMS > 0 {
			return t.waitForLaunch(ctx, args)
		}
		return t.taskStatus(ctx, args.ID, args.Session)
	}
	session := t.current(args.Session, method)
	if session == nil {
		return failure("stale_or_unavailable_session")
	}
	if rdplink.FormMethod(method) {
		return t.formAction(ctx, session, method, args)
	}
	switch method {
	case "screenshot":
		if image == nil {
			return failure("image_response_required")
		}
		return t.screenshot(ctx, session, args, image)
	case "check_dbgs":
		raw, e := session.link.Call(ctx, method, nil, false)
		var v string
		if e != nil || rdplink.Decode(raw, &v) != nil || t.current(args.Session, method) != session {
			return failure("diagnostic_unavailable")
		}
		switch v {
		case "absent", "occupied", "not_configured", "platform_mismatch", "ambiguous", "unverified":
			return object{"success": true, "preflight": v}
		}
		return failure("diagnostic_unavailable")
	case "workspace_status":
		raw, e := session.link.Call(ctx, method, nil, false)
		var v rdpfiles.Space
		if e != nil || rdplink.Decode(raw, &v) != nil || v.Receive == nil && v.Send == nil || v.Complete != (v.Receive != nil && v.Send != nil) || t.current(args.Session, method) != session {
			return failure("workspace_unavailable")
		}
		return object{"success": true, "data": v}
	case "find_files":
		q := rdpfiles.Search{Folder: args.Folder, Contains: args.Contains}
		if !q.Valid() {
			return failure("invalid_params")
		}
		b, _ := json.Marshal(q)
		raw, e := session.link.Call(ctx, method, b, false)
		var rows rdpfiles.Matches
		if e != nil || rdplink.Decode(raw, &rows) != nil || !rows.Valid() || t.current(args.Session, method) != session {
			return failure("file_unavailable")
		}
		return object{"success": true, "data": rows}
	case "list_tasks":
		list, e := t.reportCatalog(ctx, session)
		if e != nil {
			return failure(e.Error())
		}
		out := object{"success": true, "data": list, "can_run": t.current(args.Session, "run_report") == session,
			"actions": object{rdpreport.Action: object{"description": "Отобрать строки тестового CSV по уровню. Поле без default обязательно.", "timeout_seconds": 5, "result": "report-<request_id>.csv"}}}
		if t.current(args.Session, "run_task") == session {
			out["builtins"] = []string{"demo_bat", "demo_powershell"}
		}
		return out
	case "run_task":
		if args.Parameters != nil {
			if t.current(args.Session, "run_report") != session {
				return failure("not_allowed")
			}
			return t.runReport(ctx, session, args)
		}
	case "list", "read", "upload", "download":
		return t.fileAction(ctx, method, session, args)
	}
	return t.control(ctx, session, method, args)
}

func (t *agentTerminal) taskStatus(ctx context.Context, id, session string) object {
	op, e := t.hub.ledger.Get(t.peer.PairID(), id)
	if e != nil {
		return failure(e.Error())
	}
	if !slices.Contains(t.caps, op.Kind) {
		return failure("not_allowed")
	}
	if op.Kind == "screenshot" {
		return t.output(op)
	}
	if (rdplink.FormMethod(op.Kind) || op.Kind == "run_report" || rdpfiles.WorkMethod(op.Kind)) && !t.accessNow(ctx, t.current(session, op.Kind), op.Kind) {
		return failure("stale_or_unavailable_session")
	}
	if session != "" && op.Kind != "upload" && op.Kind != "download" {
		s := t.current(session, "task_status")
		if s == nil {
			return failure("stale_or_unavailable_session")
		}
		return t.refresh(ctx, s, op)
	}
	return t.output(op)
}
func (t *agentTerminal) output(op rdpops.Operation) object {
	t.mu.Lock()
	job := t.jobs[op.ID]
	t.mu.Unlock()
	op.State = job.effectiveState(op)
	out := object{"success": true, "request_id": op.ID, "state": string(op.State), "action": op.Kind, "updated_ms": op.Updated}
	if rdplink.FormMethod(op.Kind) {
		out["verified"] = op.State == rdpops.Succeeded
		if op.Kind == "open_test_form" && op.State == rdpops.Succeeded {
			out["launch_id"] = op.ID
		}
	}
	if job.code != "" {
		out["reason"] = job.code
	}
	if job.ready != "" {
		out["toolkit"] = t.readiness(job)
	}
	if job.result != nil {
		out["execution"] = job.result
	} else if op.Kind == "run_task" && op.Final() {
		if v, ok := t.hub.ledger.TaskReceipt(t.peer.PairID(), op); ok {
			out["execution"] = rdpterminal.Report{Operation: op, Task: &v}
		}
	}
	if rdpfiles.WorkMethod(op.Kind) {
		if v, ok := t.hub.ledger.Prepared(t.peer.PairID(), op); ok {
			out["prepared"] = v
			if v.Reason != "" {
				out["reason"] = v.Reason
			}
		}
	}
	if op.Kind == "run_report" {
		out["action"] = "run_task"
		if v, _, e := t.hub.ledger.Report(t.peer.PairID(), op.ID); e == nil && op.Final() {
			out["scenario"] = v
			if v.Reason != "" {
				out["reason"] = v.Reason
			}
			if op.State == rdpops.Succeeded && v.Steps == 3 {
				out["file"] = "report-" + op.ID + ".csv"
			}
		}
	}
	fileProgress(out, op, job.file, true)
	return out
}

// A stopped worker may have failed to record both its receipt and the
// fallback "unknown" state. Never advertise that worker as still running.
func (job agentJob) effectiveState(op rdpops.Operation) rdpops.State {
	if (op.Kind == "upload" || op.Kind == "download") && (op.State == rdpops.Running || op.State == rdpops.Starting) &&
		!job.busy && job.code == "journal_unavailable" {
		return rdpops.Unknown
	}
	return op.State
}

// Keep names and checksums out of the monitor. An old success without a
// durable receipt must not look like a verified zero-byte transfer.
func fileProgress(out object, op rdpops.Operation, live rdpfiles.Result, includeReceipt bool) {
	if op.Kind != "upload" && op.Kind != "download" {
		return
	}
	if op.State != rdpops.Succeeded {
		if live.SHA256 != "" || op.State == rdpops.Starting || op.State == rdpops.Running {
			out["size"], out["offset"] = live.Size, live.Offset
		}
		return
	}
	size, digest, ok := op.FileReceipt()
	if ok {
		out["size"], out["offset"] = size, size
	}
	if includeReceipt {
		out["result_available"] = ok
		if ok {
			out["sha256"] = digest
			if live.Target != "" {
				out["target"] = live.Target
			}
		}
	}
}

func (t *agentTerminal) fileAction(ctx context.Context, m string, s *agentSession, a agentArgs) object {
	req := rdpfiles.Request{Op: m, ID: a.ID, Source: a.Source, Target: a.Target, Root: a.Root, Offset: a.Offset, Limit: a.Limit}
	if m == "read" {
		req.Root = "logs"
	}
	transfer := m == "upload" || m == "download"
	owner := t.peer.PairID()
	call := func(ctx context.Context, b json.RawMessage) (json.RawMessage, error) {
		if t.current(a.Session, m) != s {
			return nil, rdpfiles.ErrInterrupted
		}
		response, err := s.link.CallChecked(ctx, m, b, transfer, func() bool { return t.current(a.Session, m) == s })
		if err != nil || t.current(a.Session, m) != s {
			return nil, rdpfiles.ErrInterrupted
		}
		return response, nil
	}
	if !transfer {
		r, e := t.files.Run(ctx, owner, req, call, nil)
		if e != nil {
			return failure(fileIssue(e))
		}
		return object{"success": true, "data": r}
	}
	if a.Target == "" || a.Source == "" {
		return failure("invalid_params")
	}
	target := rdpops.Hash(owner, m, strings.ToLower(a.Target))
	fp := rdpops.Hash(m, a.Source, a.Target)
	// A second call may only resume the same receiver transaction. No generic
	// operation is ever retried here. The receiver checks the manifest again.
	t.mu.Lock()
	op, first, e := t.hub.ledger.Reserve(owner, a.ID, m, target, fp)
	if e != nil {
		t.mu.Unlock()
		return failure(e.Error())
	}
	job := t.jobs[a.ID]
	if !first && job.effectiveState(op) != op.State {
		// Require a successful write before attempting any recovery. The
		// receiver can only confirm or resume the original transaction.
		if op, e = t.hub.ledger.Update(owner, a.ID, rdpops.Unknown); e != nil {
			t.mu.Unlock()
			return failure(e.Error())
		}
	}
	if job.busy || !first && op.State != rdpops.Unknown {
		t.mu.Unlock()
		return t.output(op)
	}
	if !first {
		if op, e = t.hub.ledger.Update(owner, a.ID, rdpops.Running); e != nil {
			t.mu.Unlock()
			return failure(e.Error())
		}
	}
	job.busy = true
	job.code = ""
	t.jobs[a.ID] = job
	t.mu.Unlock()
	t.hub.wg.Go(func() {
		task, cancel := context.WithTimeout(t.hub.ctx, 30*time.Minute)
		defer cancel()
		_, e := t.hub.ledger.Update(owner, a.ID, rdpops.Running)
		var result rdpfiles.Result
		if e == nil {
			guarded := rdpfiles.WithGuard(task, func() bool { return task.Err() == nil && t.current(a.Session, m) == s })
			result, e = t.files.Run(guarded, owner, req, call, func(r rdpfiles.Result) {
				t.mu.Lock()
				j := t.jobs[a.ID]
				j.file = r
				t.jobs[a.ID] = j
				t.mu.Unlock()
			})
		}
		t.mu.Lock()
		j := t.jobs[a.ID]
		j.busy = false
		if e == nil {
			j.file = result
			e = t.hub.ledger.CompleteTransfer(owner, a.ID, result.Size, result.SHA256)
			if e != nil {
				// Publication may already have happened. Keep the same ID and
				// allow only a verified replay of the receiver's transaction.
				_, _ = t.hub.ledger.Update(owner, a.ID, rdpops.Unknown)
			}
		} else {
			j.code = fileIssue(e)
			state := rdpops.Failed
			if !first || task.Err() != nil || errors.Is(e, rdpfiles.ErrUnknown) || errors.Is(e, rdpfiles.ErrInterrupted) || errors.Is(e, rdpops.ErrJournal) {
				state = rdpops.Unknown
			}
			_, e = t.hub.ledger.Update(owner, a.ID, state)
		}
		if e != nil {
			j.code = "journal_unavailable"
		}
		t.jobs[a.ID] = j
		t.mu.Unlock()
	})
	return t.output(op)
}
func fileIssue(err error) string {
	for _, e := range []error{rdpfiles.ErrDenied, rdpfiles.ErrMissing, rdpfiles.ErrIO, rdpfiles.ErrSpace, rdpfiles.ErrQuota, rdpfiles.ErrExists, rdpfiles.ErrChanged, rdpfiles.ErrConflict, rdpfiles.ErrIntegrity, rdpfiles.ErrUnknown, rdpfiles.ErrProtocol, rdpfiles.ErrInterrupted} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return "transfer_unavailable"
}
func (t *agentTerminal) monitorSnapshot() object {
	out := t.status()
	delete(out, "next_request_id")
	delete(out, "success")
	for _, s := range out["sessions"].([]object) {
		delete(s, "session")
	}
	jobs := []object{}
	if t.authorized() {
		rows, _ := t.hub.ledger.Recent(t.peer.PairID())
		for _, row := range rows {
			if !slices.Contains(t.caps, row.Kind) {
				continue
			}
			t.mu.Lock()
			j := t.jobs[row.ID]
			t.mu.Unlock()
			row.State = j.effectiveState(row)
			entry := object{"request_id": row.ID, "method": row.Kind, "state": string(row.State), "updated_ms": row.Updated, "channel": j.channel, "toolkit": t.readiness(j)}
			if rdpfiles.WorkMethod(row.Kind) && !t.has(row.Kind) {
				continue
			}
			if row.Kind == "run_report" {
				if !t.has("run_report") || !row.Final() {
					continue
				}
				v, _, e := t.hub.ledger.Report(t.peer.PairID(), row.ID)
				if e != nil {
					continue
				}
				entry["method"] = "run_task"
				entry["scenario"] = v
			}
			fileProgress(entry, row, j.file, false)
			jobs = append(jobs, entry)
		}
	} else {
		out["sessions"] = []object{}
	}
	out["jobs"] = jobs
	return out
}
