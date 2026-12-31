# Исследование текущего механизма

## Источники и полнота

На 29.12.2026 проверены рабочее дерево поверх `baed704`, действующие спецификации [агента](../../../specs/rdp-session-agent/spec.md) и [монитора](../../../specs/proxy-monitor/spec.md), содержимое локального `Toolkit-RDP-26.D28.S18-d669357e98eef4b5-win-x64.zip`. В ZIP совпали SHA-256 с его ведомостью у EXE агента, EXE GoProxy и EPF. Это проверка состава, не доказательство происхождения. Хеши агента и обработки для воспроизведения:

| Файл | SHA-256 |
| --- | --- |
| Agent/toolkit-agent.exe | `869116e74e50c76bdaee9a297bc709722ab02836a6e6862cc6ae4cea136b7667` |
| Terminal/MCPToolkit__26_D28_S18.epf | `92ee56c69d072fd32fa027bce7c85161452b67ddd136550f76e0c5ffc6ac7a9d` |

[Connect-Agent.ps1](../../../../native_components/MCPRdpPlugin/distribution/Connect-Agent.ps1) существует локально, в проверенном ZIP его нет. Графический установщик и ввод кода не испытывались. Доступ к рабочим RDP и базам для проектирования не использовался.

## Текущий механизм

1. Установщик стороны Agent сверяет файлы и ставит EXE в профиль пользователя. Привязка и автозапуск выполняются отдельно. Локальный мастер готовит пакет на ПК, переносит EPF и сертификат, выбирает цель, сохраняет политику и требует обратного файла и перезапуска. Новому мастеру нельзя ставить эти действия в зависимость от наличия 1С.
2. Цикл агента запрашивает уже известного партнёра. В GoProxy при пустом списке терминалов обработчик не создаётся. После разделения потоков новая сторона не пройдёт проверку доверенной пары. Одной формы ввода кода недостаточно.
3. При подключении проверяются сертификаты. На ПК отдельно хранится ключ клиента MCP. Владелец видит только пересечение возможностей. Методы для рабочей области и отладки ограничены дополнительно на клиенте и терминале. Снимок может быть доступен при пустом списке прав, поэтому ожидание кода нельзя представлять как связанную пару с пустым списком.
4. Обработчик сравнивает хеш всего config.json с исходным значением. Изменение файла на ходу может разорвать авторизацию сразу всех терминалов. Источники монитора фиксируются при старте. Нужна отдельная публикация состава пар.
5. Выборка регистраций читает профиль Windows. Выдача и запуск проверяют `test_only`, список целей и пути к платформам. Проверка готовности отделена от выбора. В route при отсутствии Probes для действующего канала возвращается `no_delegation`. Одна привязка терминала не разрешает даже контрольное чтение. В resolve выбор по проекту требует известный проект на ПК. Без проекта остаётся разовый выбор регистрации.

## Подтверждённые объекты и точки изменения

| Объект / метод | Источник | Роль |
| --- | --- | --- |
| Install, EnableStartup, Remove | [Setup.ps1](../../../../native_components/MCPRdpPlugin/distribution/Setup.ps1), [упаковка](../../../../native_components/MCPRdpPlugin/distribution/package.py) | Установка по сторонам, папки версий, журнал и совместимость файлов |
| Профили и контроль EXE | [плагин](../../../../native_components/MCPRdpPlugin/plugin.cpp), [Dev](../../../../native_components/MCPRdpPlugin/distribution/DEV.md) | Отдельные имена DVC, проверка парного GoProxy, загрузка DLL в новый процесс mstsc |
| desktop.loop, connect и splitDVC | [терминал](../../../../go-proxy/cmd/toolkit-agent/desktop_windows.go), [DVC](../../../../go-proxy/internal/rdpdesktop/conn_windows.go), [маршрут](../../../../go-proxy/rdp_stream_windows.go) | Открытие потока на терминале, разделение MCPD и MCPA на ПК |
| OpenProfile, Trust, Peer, config | [доверие](../../../../go-proxy/internal/rdplink/trust_windows.go), [проверки](../../../../go-proxy/internal/rdplink/wire_windows_test.go) | Профиль владельца, TLS 1.3, срок сертификата и отзыв |
| openAgents, agentsWithProfile, authorized, accept | [старт](../../../../go-proxy/main.go), [терминалы](../../../../go-proxy/rdp_agent_windows.go), [тесты](../../../../go-proxy/rdp_agent_windows_test.go) | Создание обработчиков, неизменность настроек, карта подключений и защита от дублей |
| Access.Caps, Open, guard | [права](../../../../go-proxy/internal/rdplink/policy_windows.go), [агент](../../../../go-proxy/internal/rdpterminal/service_windows.go), [файлы](../../../../go-proxy/internal/rdpterminal/work_windows.go) | Набор действий на обеих сторонах и проверка во время задания |
| Discover, launcher.start, resolve, route, probe | [базы](../../../../go-proxy/internal/rdplaunch/catalog_windows.go), [запуск](../../../../go-proxy/internal/rdplaunch/launch_windows.go), [отладка](../../../../go-proxy/internal/rdplaunch/debug_windows.go), [GoProxy](../../../../go-proxy/rdp_control_windows.go) | Проверка регистрации, платформы и фактической готовности отдельно от запуска |
| startMonitor, connectAgents, terminalSnapshots | [монитор](../../../../go-proxy/monitor_windows.go), [агенты](../../../../go-proxy/monitor_agent_windows.go), [тесты](../../../../go-proxy/monitor_agent_windows_test.go) | Локальный вход, источник запроса, видимость по monitor.terminals и история |

## Ограничения 1С

Прикладные объекты, серверная логика, транзакции и конфигурация 1С остаются прежними. Проверяется внешняя обработка S18 как готовый клиент. Доверие к ПК не удостоверяет пользователя 1С. Выбор проекта и параметров входа остаётся в Harness. [TASK-105](../../edinyy-reestr-proektov-i-baz-1s-v-goproxy/tasks/TASK-105.md) отвечает за сопоставление проекта, регистрации и истории. [TASK-116](../2026-12-31-sbros-kanala-s-pereprivyazkoy/tasks/TASK-116.md) относится к сбросу канала базы. [Ввод в окнах](../../upravlenie-polzovatelskim-interfeysom-v-rdp/README.md) отложен. Эти работы не дублируются.

## Гипотезы и открытые вопросы

### Windows Server 2012 R2 x64

В предоставленном примере Windows показала ошибку запуска. Версия ОС 6.3.9600 соответствует [Server 2012 R2](https://learn.microsoft.com/en-us/windows/win32/sysinfo/operating-system-version). В команде проверки пути на снимке переменная LOCALAPPDATA была искажена. Вывод «EXE не установлен» не доказывает отсутствия файла.

В [заголовке PE](https://learn.microsoft.com/en-us/windows/win32/debug/pe-format) релизного агента указаны версии ОС и подсистемы 10.0, в бинарном файле видна версия Go 1.27.5. [Начиная с Go 1.21](https://go.dev/doc/go1.21#windows) минимальны Windows 10 или Server 2016. Проект требует [Go 1.25](../../../../go-proxy/go.mod) и использует [os.OpenRoot](../../../../go-proxy/internal/rdptasks/staging_windows.go). Откат компилятора до 1.20 без переработки не подходит. Несовместимость подтверждена по требованиям. Код отказа конкретной копии неизвестен.

Дополнительные ограничения касаются [снимков](../../../../go-proxy/internal/rdplaunch/screen_windows.go) и [запуска отладки](../../../../go-proxy/internal/rdplaunch/process_windows.go). [SetThreadDpiAwarenessContext](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setthreaddpiawarenesscontext) требует Server 2016, [режим Per Monitor v2](https://learn.microsoft.com/en-us/windows/win32/hidpi/dpi-awareness-context) появился позже. Для задания процесса отладки используется [JOB_LIST](https://learn.microsoft.com/en-us/windows/win32/api/processthreadsapi/nf-processthreadsapi-updateprocthreadattribute). Достаточность одной проверки номера версии для всего набора не подтверждена.

### Первая привязка

Нужна проверка совместимой поддерживаемой библиотеки для аутентификации по короткому коду и передачи открытых сертификатов. [RFC 9382](https://www.rfc-editor.org/rfc/rfc9382.html) описывает пример подхода. Конкретная библиотека не выбрана. Для подтверждения пригодности нужны проверка реализации и отрицательные тесты на стенде. Собственный криптографический алгоритм не планируется.
