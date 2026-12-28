package rdpdesktop

// ReviewChoice binds the confirmation to a snapshot, never to an index in a
// refreshed list. Only a trusted local caller supplies these choices.
type ReviewChoice struct {
	ID, Kind string
	Confirm  func() error
}

func (c ReviewChoice) label() string {
	var kind string
	switch c.Kind {
	case "open_test_form":
		kind = "Открытие тестовой формы"
	case "select_test_item":
		kind = "Выбор тестового пункта"
	case "fill_test_field":
		kind = "Заполнение тестового поля"
	case "type_test_digits":
		kind = "Проверка редактора тестовой строки 1С"
	case "start_1c":
		kind = "Запуск 1С"
	case "ensure_toolkit":
		kind = "Запуск Toolkit"
	case "run_task", "run_report":
		kind = "Выполнение задания"
	case "stop_process":
		kind = "Остановка задания"
	case "copy_file", "move_file", "archive_files":
		return "Подготовка файлов · " + c.ID
	case "upload":
		kind = "Передача на терминал"
	case "download":
		kind = "Получение с терминала"
	default:
		return ""
	}
	return kind + " · " + c.ID
}

func (t *tray) review(selectItem func([]item) Event, confirm func(string) bool) string {
	const stale = "Сверка не сохранена. Проверьте привязку ПК и заново откройте список."
	const canceled = "Сверка отменена. Запись не изменена."
	generation := t.generation
	valid := func() bool { return !t.revoked && !t.stopped && t.generation == generation && t.ctx.Err() == nil }
	if !valid() {
		return stale
	}
	rows, err := t.reviews()
	if err != nil {
		return "Список недоступен. Проверьте привязку ПК и журнал."
	}
	var choices []item
	for i, c := range rows {
		if label := c.label(); label != "" && c.ID != "" && c.Confirm != nil {
			choices = append(choices, item{Event(i + 1), label})
		}
	}
	if len(choices) == 0 {
		return "В текущем списке нет операций с неизвестным исходом."
	}
	id := selectItem(choices)
	if id <= 0 || int(id) > len(rows) {
		return canceled
	}
	c := rows[id-1]
	if c.label() == "" || c.ID == "" || c.Confirm == nil || !valid() {
		return stale
	}
	prompt := c.label() + "\r\n\r\nИсход операции неизвестен. Сначала вручную проверьте, что произошло на терминале.\r\n\r\n" +
		"Сверка снимет блокировку этой цели в журнале терминала. Если прежнее действие уже выполнено, новый запрос может повторить его. Сама сверка ничего не запускает.\r\n\r\n" +
		"Вы проверили именно эту операцию и хотите отметить её как сверенную?"
	if !confirm(prompt) {
		return canceled
	}
	if !valid() || c.Confirm() != nil {
		return stale
	}
	return "Сверка сохранена. Действие не повторялось.\r\n" + c.label()
}
