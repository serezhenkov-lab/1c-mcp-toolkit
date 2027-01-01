# Развёртывание рабочего места разработчика на Windows

## 1. Получите исходники

Установите Git for Windows и откройте PowerShell. Клонируйте репозиторий в короткий путь с поддержкой длинных имён. В архиве OpenSpec есть пути, которые превышают стандартный предел Windows.

```powershell
git clone -c core.longpaths=true https://github.com/serezhenkov-lab/1c-mcp-toolkit.git C:\1C\dev\1c-mcp-toolkit
Set-Location C:\1C\dev\1c-mcp-toolkit
git status -sb
```

В свежем клоне `main` должна совпадать с `origin/main`. Для отправки изменений настройте учётную запись GitHub с правом записи и задайте имя и почту автора коммитов в Git.

В клоне есть исходники GoProxy и Python-прокси, XML и BSL обработок 1С, исходники нативных компонентов, тесты и OpenSpec. Тестовую базу, настройки MCP-клиента и подключения к RDP подготовьте отдельно. Токены, журналы, локальные базы и файлы обмена держите вне Git. Готовые установочные комплекты доступны в [релизах GitHub](https://github.com/serezhenkov-lab/1c-mcp-toolkit/releases).

## 2. Установите инструменты и проверьте сборку

- **GoProxy.** Установите Go для Windows x64. Минимальную версию задаёт директива `go` в [go.mod](../go-proxy/go.mod). На момент написания требуется Go 1.26. При первой сборке Go скачает модули.
- **Обработка 1С.** Установите клиент и Конфигуратор. В проекте сборка и проверка выполнялись на 8.3.27.2342. Подготовьте отдельную тестовую базу.
- **Python.** Для генераторов, проверок и упаковки используйте Python 3.10 или новее. Если нужен Python-прокси, создайте окружение и установите зависимости из [requirements.txt](../requirements.txt) по [README](../README.md).
- **Нативные компоненты и RDP.** Для их пересборки понадобятся MSVC x64, Windows SDK и CMake. Скрипт RDP-плагина в обычной консоли ищет Visual Studio Build Tools 18. Из настроенной консоли x64 Native Tools он использует выбранный компилятор.

Из корня проекта соберите GoProxy в локальную папку и запустите тесты.

```powershell
New-Item -ItemType Directory -Force .local\dev | Out-Null
Push-Location go-proxy
go build -o ..\.local\dev\toolkit-proxy.exe .
go test ./...
Pop-Location
python -B 1c/runtime/generate.py --check
python -B -m unittest discover -s tests -p "test_runtime_generation.py" -v
```

Выполните тесты в обычной консоли Windows. Песочница может запретить создание жёсткой ссылки в `TestReportGuard/hardlink`.

Для первой проверки связи можно открыть EPF, указанную в [README](../README.md). После правок BSL обновите общие модули по [инструкции генератора](../1c/runtime/README.md). Соберите `1c/MCPToolkit/MCPToolkit.xml` в Конфигураторе через `/LoadExternalDataProcessorOrReportFromFiles` и сохраните EPF в `.local\dev`. Если для сборки используете MXC или навыки 1c-harness, настройте их на новом ПК отдельно.

## 3. Проверьте связь с тестовой базой

Создайте `.local\dev\config.json` рядом с EXE. Пример использует порт 16004 и канал `dev-local`. Если порт занят, выберите свободный и измените адрес MCP.

```json
{
  "port": 16004,
  "channels": ["dev-local"]
}
```

```powershell
& .\.local\dev\toolkit-proxy.exe
```

1. Войдите в изолированную тестовую базу под отдельным пользователем с отключённой защитой от опасных действий. Проверьте имя текущего пользователя и состояние флажка.
2. Откройте EPF. Выберите **Файловый прокси**, укажите абсолютный путь к `.local\dev\exchange` и Channel ID `dev-local`. Подключите форму. Подпапку канала обработка добавит сама.
3. Добавьте в MCP-клиент HTTP-адрес `http://127.0.0.1:16004/mcp?channel=dev-local`. Вызовите `get_channel_status`, затем `execute_query` с запросом `ВЫБРАТЬ 1 КАК Значение`. Ожидаемый результат — одна строка со значением `1`.
4. После проверки отключите форму и завершите тестовый прокси. Выполните `git status -sb`.

Подробности настройки файлового канала приведены в [FILE_TRANSPORT.md](../FILE_TRANSPORT.md).

## 4. Подготовьте RDP при необходимости

Для прямого виртуального канала возьмите GoProxy, плагин mstsc, EPF и агент из одного ZIP. Установите компоненты на ПК и терминал по [инструкции комплекта](../native_components/MCPRdpPlugin/distribution/README.md), переподключите RDP и проверьте канал на тестовой базе. Для изменений в транспорте и плагине используйте [порядок сборки Dev](../native_components/MCPRdpPlugin/README.md#отдельный-комплект-dev).
