# TASK-093. Сравнение имён и схем входов

Для сетевых подключений в ячейке указаны Streamable HTTP и SSE. В строке одного имени одинаковые номера означают одну входную схему во всех таблицах. Прочерк означает отсутствие имени. В разделе показаны только имена, встречающиеся хотя бы в одном из его столбцов.
Для server-object одна ячейка соответствует прямой проверке объекта EPF через COM без сети и формы.
Ошибок сверки имён и входных схем — 0. Результаты исполнения в эти снимки не входят.

## Форма

| Имя | http | file | dvc | embedded | python | python-file |
|---|---|---|---|---|---|---|
| Всего | 18 / 18 | 19 / 19 | 15 / 15 | 14 / 14 | 18 / 18 | 18 / 18 |
| close_1c_session | 2 / 2 | 2 / 2 | — / — | 1 / 1 | 2 / 2 | 2 / 2 |
| execute_code | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| execute_code_operation | 1 / 1 | 1 / 1 | 1 / 1 | — / — | 1 / 1 | 1 / 1 |
| execute_query | 3 / 3 | 3 / 3 | 1 / 1 | 2 / 2 | 3 / 3 | 3 / 3 |
| find_references_to_object | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_access_rights | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_bsl_syntax_help | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_channel_status | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_event_log | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_link_of_object | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_metadata | 3 / 3 | 3 / 3 | 1 / 1 | 2 / 2 | 3 / 3 | 3 / 3 |
| get_object_by_link | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| get_operation | 2 / 2 | 2 / 2 | 1 / 1 | — / — | 2 / 2 | 2 / 2 |
| get_operation_by_request_id | 1 / 1 | 1 / 1 | 1 / 1 | — / — | 1 / 1 | 1 / 1 |
| get_screenshot | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 | 1 / 1 | 1 / 1 |
| list_channels | 1 / 1 | 1 / 1 | 1 / 1 | — / — | 1 / 1 | 1 / 1 |
| request_clock_probe | — / — | 1 / 1 | — / — | — / — | — / — | — / — |
| restart_1c_session | 2 / 2 | 2 / 2 | — / — | 1 / 1 | 2 / 2 | 2 / 2 |
| set_approval_mode | 2 / 2 | 2 / 2 | — / — | 1 / 1 | 1 / 1 | 1 / 1 |

## Отладка и замеры

| Имя | http-debug | file-debug | file-debug-dynamic | embedded-debug |
|---|---|---|---|---|
| Всего | 37 / 37 | 38 / 38 | 38 / 38 | 33 / 33 |
| close_1c_session | 2 / 2 | 2 / 2 | 2 / 2 | 1 / 1 |
| debug_attach | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_clear_breakpoint | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_continue | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_detach | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_get_call_stack | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_get_variables | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_clear | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_compare | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_delete | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_extend | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_list | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_pin | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_recover | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_results | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_start | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_measure_stop | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_set_breakpoint | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_status | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| debug_wait_for_stop | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| execute_code | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| execute_code_operation | 1 / 1 | 1 / 1 | 1 / 1 | — / — |
| execute_query | 3 / 3 | 3 / 3 | 3 / 3 | 2 / 2 |
| find_references_to_object | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_access_rights | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_bsl_syntax_help | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_channel_status | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_event_log | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_link_of_object | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_metadata | 3 / 3 | 3 / 3 | 3 / 3 | 2 / 2 |
| get_object_by_link | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| get_operation | 2 / 2 | 2 / 2 | 2 / 2 | — / — |
| get_operation_by_request_id | 1 / 1 | 1 / 1 | 1 / 1 | — / — |
| get_screenshot | 1 / 1 | 1 / 1 | 1 / 1 | 2 / 2 |
| list_channels | 1 / 1 | 1 / 1 | 1 / 1 | — / — |
| request_clock_probe | — / — | 1 / 1 | 1 / 1 | — / — |
| restart_1c_session | 2 / 2 | 2 / 2 | 2 / 2 | 1 / 1 |
| set_approval_mode | 2 / 2 | 2 / 2 | 2 / 2 | 1 / 1 |

## Серверный исполнитель

| Имя | go-host | python-host | server-object |
|---|---|---|---|
| Всего | 9 / 9 | 9 / 9 | 8 |
| execute_code | 3 / 3 | 3 / 3 | 4 |
| execute_query | 3 / 3 | 3 / 3 | 2 |
| find_references_to_object | 1 / 1 | 1 / 1 | 2 |
| get_access_rights | 1 / 1 | 1 / 1 | 2 |
| get_bsl_syntax_help | 1 / 1 | 1 / 1 | — |
| get_event_log | 1 / 1 | 1 / 1 | 2 |
| get_link_of_object | 1 / 1 | 1 / 1 | 2 |
| get_metadata | 3 / 3 | 3 / 3 | 2 |
| get_object_by_link | 1 / 1 | 1 / 1 | 2 |

## Смешанные версии

| Имя | dvc-legacy | dvc-reads | embedded-debug-legacy-sse |
|---|---|---|---|
| Всего | 7 / 7 | 14 / 14 | 33 / 14 |
| close_1c_session | — / — | — / — | 1 / 1 |
| debug_attach | — / — | — / — | 1 / — |
| debug_clear_breakpoint | — / — | — / — | 1 / — |
| debug_continue | — / — | — / — | 1 / — |
| debug_detach | — / — | — / — | 1 / — |
| debug_get_call_stack | — / — | — / — | 1 / — |
| debug_get_variables | — / — | — / — | 1 / — |
| debug_measure_clear | — / — | — / — | 1 / — |
| debug_measure_compare | — / — | — / — | 1 / — |
| debug_measure_delete | — / — | — / — | 1 / — |
| debug_measure_extend | — / — | — / — | 1 / — |
| debug_measure_list | — / — | — / — | 1 / — |
| debug_measure_pin | — / — | — / — | 1 / — |
| debug_measure_recover | — / — | — / — | 1 / — |
| debug_measure_results | — / — | — / — | 1 / — |
| debug_measure_start | — / — | — / — | 1 / — |
| debug_measure_stop | — / — | — / — | 1 / — |
| debug_set_breakpoint | — / — | — / — | 1 / — |
| debug_status | — / — | — / — | 1 / — |
| debug_wait_for_stop | — / — | — / — | 1 / — |
| execute_code | — / — | — / — | 2 / 2 |
| execute_code_operation | 1 / 1 | 1 / 1 | — / — |
| execute_query | 1 / 1 | 1 / 1 | 2 / 2 |
| find_references_to_object | — / — | 1 / 1 | 2 / 2 |
| get_access_rights | — / — | 1 / 1 | 2 / 2 |
| get_bsl_syntax_help | — / — | 1 / 1 | 2 / 2 |
| get_channel_status | 1 / 1 | 1 / 1 | 1 / 1 |
| get_event_log | — / — | 1 / 1 | 2 / 2 |
| get_link_of_object | — / — | 1 / 1 | 2 / 2 |
| get_metadata | 1 / 1 | 1 / 1 | 2 / 2 |
| get_object_by_link | — / — | 1 / 1 | 2 / 2 |
| get_operation | 1 / 1 | 1 / 1 | — / — |
| get_operation_by_request_id | 1 / 1 | 1 / 1 | — / — |
| get_screenshot | — / — | 1 / 1 | 2 / 2 |
| list_channels | 1 / 1 | 1 / 1 | — / — |
| restart_1c_session | — / — | — / — | 1 / 1 |
| set_approval_mode | — / — | — / — | 1 / 1 |

## Исходные снимки

| Имя | before/dvc | before/embedded | before/embedded-debug | before/file | before/http | before/python |
|---|---|---|---|---|---|---|
| Всего | 6 / 6 | 14 / 14 | 33 / 14 | 18 / 18 | 17 / 17 | 15 / 15 |
| close_1c_session | — / — | 1 / 1 | 1 / 1 | 2 / 2 | 2 / 2 | 2 / 2 |
| debug_attach | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_clear_breakpoint | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_continue | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_detach | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_get_call_stack | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_get_variables | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_clear | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_compare | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_delete | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_extend | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_list | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_pin | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_recover | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_results | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_start | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_measure_stop | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_set_breakpoint | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_status | — / — | — / — | 1 / — | — / — | — / — | — / — |
| debug_wait_for_stop | — / — | — / — | 1 / — | — / — | — / — | — / — |
| execute_code | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| execute_code_operation | 1 / 1 | — / — | — / — | 1 / 1 | 1 / 1 | 1 / 1 |
| execute_query | 1 / 1 | 2 / 2 | 2 / 2 | 3 / 3 | 3 / 3 | 3 / 3 |
| find_references_to_object | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_access_rights | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_bsl_syntax_help | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_channel_status | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 | 1 / 1 | — / — |
| get_event_log | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_link_of_object | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_metadata | 1 / 1 | 2 / 2 | 2 / 2 | 3 / 3 | 3 / 3 | 3 / 3 |
| get_object_by_link | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| get_operation | 1 / 1 | — / — | — / — | 2 / 2 | 2 / 2 | 2 / 2 |
| get_operation_by_request_id | 1 / 1 | — / — | — / — | — / — | — / — | — / — |
| get_screenshot | — / — | 2 / 2 | 2 / 2 | 1 / 1 | 1 / 1 | 1 / 1 |
| list_channels | — / — | — / — | — / — | 1 / 1 | 1 / 1 | — / — |
| request_clock_probe | — / — | — / — | — / — | 1 / 1 | — / — | — / — |
| restart_1c_session | — / — | 1 / 1 | 1 / 1 | 2 / 2 | 2 / 2 | 2 / 2 |
| set_approval_mode | — / — | 1 / 1 | 1 / 1 | 2 / 2 | 2 / 2 | 1 / 1 |

## Различия схем и условий

- dvc-legacy — без form_reads_v1 доступны прежние шесть имён и локальный list_channels
- dvc-reads — форма с form_reads_v1 без direct_code_v1 публикует код только через операцию
- embedded-debug-legacy-sse — прежний SSE без привязки отладчика
- embedded-debug-legacy-sse — в EPF с каталогом сверены имена и обязательность полей. Для полной проверки изменений схемы нужен прежний снимок.
- dvc/streamablehttp_client — добавлены execute_code, find_references_to_object, get_access_rights, get_bsl_syntax_help, get_event_log, get_link_of_object, get_object_by_link, get_screenshot, list_channels
- dvc/sse_client — добавлены execute_code, find_references_to_object, get_access_rights, get_bsl_syntax_help, get_event_log, get_link_of_object, get_object_by_link, get_screenshot, list_channels
- before/embedded-debug — прежний SSE без привязки отладчика
- embedded-debug/sse_client — добавлены debug_attach, debug_clear_breakpoint, debug_continue, debug_detach, debug_get_call_stack, debug_get_variables, debug_measure_clear, debug_measure_compare, debug_measure_delete, debug_measure_extend, debug_measure_list, debug_measure_pin, debug_measure_recover… (полный перечень в --json)
- file/streamablehttp_client — добавлены get_operation_by_request_id
- file/sse_client — добавлены get_operation_by_request_id
- http/streamablehttp_client — добавлены get_operation_by_request_id
- http/sse_client — добавлены get_operation_by_request_id
- python/streamablehttp_client — добавлены get_channel_status, get_operation_by_request_id, list_channels
- python/sse_client — добавлены get_channel_status, get_operation_by_request_id, list_channels
- close_1c_session — схемы 1 и 2 (/required, /title)
- execute_code — схемы 1 и 2 (/properties/code/description, /properties/code/title, /properties/execution_context/description, /properties/execution_context/title, /title)
- execute_code — схемы 1 и 3 (/properties/execution_context/enum)
- execute_code — схемы 1 и 4 (/properties/code/description, /properties/code/title, /properties/execution_context/description, /properties/execution_context/enum, /properties/execution_context/title, /title)
- execute_query — схемы 1 и 2 (/properties/include_schema/anyOf, /properties/include_schema/description, /properties/include_schema/title, /properties/include_schema/type, /properties/limit/anyOf, /properties/limit/description, /properties/limit/maximum, /properties/limit/minimum, /properties/limit/title… (полный перечень в --json)
- execute_query — схемы 1 и 3 (/properties/request_id)
- find_references_to_object — схемы 1 и 2 (/$defs, /properties/limit_hits/description, /properties/limit_hits/title, /properties/limit_per_meta/description, /properties/limit_per_meta/title, /properties/meta_filter/anyOf, /properties/meta_filter/default, /properties/meta_filter/description… (полный перечень в --json)
- get_access_rights — схемы 1 и 2 (/properties/metadata_object/description, /properties/metadata_object/title, /properties/rights_filter/anyOf, /properties/rights_filter/default, /properties/rights_filter/description, /properties/rights_filter/items, /properties/rights_filter/title, /properties/rights_filter/type… (полный перечень в --json)
- get_bsl_syntax_help — схемы 1 и 2 (/properties/content_page/description, /properties/content_page/title, /properties/keywords/description, /properties/keywords/title, /properties/limit/description, /properties/limit/title, /properties/match/description, /properties/match/title, /properties/offset/description, /properties/offset/title, /title)
- get_event_log — схемы 1 и 2 (/properties/application/anyOf, /properties/application/default, /properties/application/description, /properties/application/items, /properties/application/title, /properties/application/type, /properties/comment_contains/anyOf, /properties/comment_contains/default… (полный перечень в --json)
- get_link_of_object — схемы 1 и 2 (/properties/object_description/additionalProperties, /properties/object_description/description, /properties/object_description/title, /title)
- get_metadata — схемы 1 и 2 (/properties/attribute_mask/anyOf, /properties/attribute_mask/default, /properties/attribute_mask/description, /properties/attribute_mask/title, /properties/attribute_mask/type, /properties/extension_name/anyOf, /properties/extension_name/default, /properties/extension_name/description… (полный перечень в --json)
- get_metadata — схемы 1 и 3 (/properties/request_id)
- get_object_by_link — схемы 1 и 2 (/properties/link/description, /properties/link/title, /title)
- get_operation — схемы 1 и 2 (/additionalProperties, /properties/operation_id/description, /properties/operation_id/format)
- get_screenshot — схемы 1 и 2 (/$defs, /properties/form_name/anyOf, /properties/form_name/default, /properties/form_name/description, /properties/form_name/title, /properties/form_name/type, /properties/highlight_rects/anyOf, /properties/highlight_rects/default, /properties/highlight_rects/description… (полный перечень в --json)
- restart_1c_session — схемы 1 и 2 (/required, /title)
- set_approval_mode — схемы 1 и 2 (/properties/mode/enum)
