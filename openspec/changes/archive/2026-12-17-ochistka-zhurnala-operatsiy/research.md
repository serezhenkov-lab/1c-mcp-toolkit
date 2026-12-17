# Состояние журнала до TASK-029 (f31718d)

По [journal.go](https://github.com/serezhenkov-lab/1c-mcp-toolkit/blob/f31718d870f42f341349525b0456e4e5cbfbd7b0/go-proxy/journal.go) срок результата составляет 24 часа. Очистка при чтении снимка или резервировании нового ключа освобождает содержимое, но COUNT(*) по operations включает result_expired. Лимиты составляют 10 000 строк, 64 МиБ результатов и прогресса, 4 МиБ на один результат и 32 768 страниц SQLite. Размер страницы следует измерять.

В [dispatch_windows.go](https://github.com/serezhenkov-lab/1c-mcp-toolkit/blob/f31718d870f42f341349525b0456e4e5cbfbd7b0/go-proxy/dispatch_windows.go) очистка file_dispatch привязана к завершению уборки файлов и работает отдельно по каналам. В простое этот механизм не запускается. Проверка по исходникам, без доступа к рабочей базе.
