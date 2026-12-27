# TASK-058. Проверенный каталог HTTP с отладкой

[Результаты и методика](comparison.md) · [Матрица TASK-093](../../TASK-093/evidence/matrix.md)

Имена и входные схемы совпали с вариантом `http-debug` из TASK-093 на обоих протоколах. Снимки до выбора, Streamable HTTP и SSE совпали также по описаниям и выходным схемам. При сравнении объекты сортировали по ключам, списки сохранили в исходном порядке.

Для SHA-256 использован JSON UTF-8 с `ensure_ascii=False`, `sort_keys=True`, без пробелов между полями и завершающего перевода строки.

| Содержание | SHA-256 |
|---|---|
| Полные определения по имени | `3008579c555b67f5e32be52295a201cc5dbf28a039aff3487850a0290cc88922` |
| Входные схемы по имени | `7012029bb665c3a18cfa530b6573ee22750490bcd265ebbb66ab064974251128` |

| Раздел | Имя | SHA-256 входной схемы |
|---|---|
| Основные | `close_1c_session` | `7049f7cc3b45b772a7fd756301fb3d5f3b023b8ae045538f33fcce77e9e4f879` |
| Основные | `execute_code` | `35ca8755a76dd0f845ac1da97721c3f1c3c0f1d21f0ccd556831f23f6384008d` |
| Основные | `execute_code_operation` | `03f885679f13a7fcd4afc5602905fb621797607ec23547020d8ea77336d2e767` |
| Основные | `execute_query` | `6876d5e1fb1bbbadca5e6b93b602230e2af55fec7a42ace0d398ca6cb089a380` |
| Основные | `find_references_to_object` | `5e1084466f66612d88da582e91e5739323e2d7ea030be64ac05770dcb3b4fcee` |
| Основные | `get_access_rights` | `cac44f6de02d38a7d758ccb5a2783f12627d2b258cab7f56e839c89d236148d7` |
| Основные | `get_bsl_syntax_help` | `ebe07cb0cfc55a8e11cc3b911e188060eacc3cd78ee9eaa7deac26bcc927c89b` |
| Основные | `get_channel_status` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Основные | `get_event_log` | `372b4b4d0b3a9c461fd8247a0fcfe359fbf7182e908fa8eef6b6bea5bd8313ec` |
| Основные | `get_link_of_object` | `3dde5fd824714e3bb66130d53af0032193e272526b1e52dd4600a91b03921d2d` |
| Основные | `get_metadata` | `685be22c0247bf33a979a62fc6d870e39c819d9fe2271013e77dcf310399c547` |
| Основные | `get_object_by_link` | `9d3d93c97e224478444ab861058198500b3e053e3b16827466a3f063e0c9afc6` |
| Основные | `get_operation` | `976185e05f34528c719403c97b1b63e74f75c57e4d8e1c9232a3a90cd3dec52c` |
| Основные | `get_operation_by_request_id` | `9e681b07e8fcfe6345b6b090f174b6c549365d27cfb28976ce7d0be4bcdaecb0` |
| Основные | `get_screenshot` | `9ceeaac07bffcb6470eecd47cc4f5670e569a837d7a28decd0fd3a9fbd794dca` |
| Основные | `list_channels` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Основные | `restart_1c_session` | `a29080b091ad00f63fc69af7ced70542d0df4d16c3b3250decc4e032b32ecef6` |
| Основные | `set_approval_mode` | `ba50193f24dbeb983e632035ffe913b212286248fd99b30769f9354703f0e152` |
| Отладка | `debug_attach` | `cedab2d0bf597a6bcb66ea3850a6c6fa3895bd17641ac2cd7a8041008c5b7ecb` |
| Отладка | `debug_clear_breakpoint` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Отладка | `debug_continue` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Отладка | `debug_detach` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Отладка | `debug_get_call_stack` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Отладка | `debug_get_variables` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Отладка | `debug_set_breakpoint` | `9ecae5a01c0a8e69b01be8b7a0f11a610326ceae0cd8452c00ba631af7a8b6cd` |
| Отладка | `debug_status` | `cedab2d0bf597a6bcb66ea3850a6c6fa3895bd17641ac2cd7a8041008c5b7ecb` |
| Отладка | `debug_wait_for_stop` | `99334726611ccf58a148b0814696bfa6fe08c1b2d027e946beccf5a74331c9aa` |
| Замеры | `debug_measure_clear` | `39327bcee1314331284f79891e1a5c033cab6b168679fded0669203943fb831d` |
| Замеры | `debug_measure_compare` | `67e3c6a8928bfb2c787e3555b2130861904a3192f652ad22c1d0e3488955254f` |
| Замеры | `debug_measure_delete` | `c075d278068df46eaa4c3e6ec74a332b14728dd0a5b858b42c266f081fd8dbf2` |
| Замеры | `debug_measure_extend` | `a07714ad2c8686ceb22177a1cdf19cd3f067545aae41c78cbe1a446dfa2a69a2` |
| Замеры | `debug_measure_list` | `3f2c3298a3c7ade97c5c14bbe8815dece0f6b172a6d8f8c4689becf8a6f9fb3e` |
| Замеры | `debug_measure_pin` | `3dd43ea4c0d403ca9185e591715b235867018174a07c85c162342de719448504` |
| Замеры | `debug_measure_recover` | `c075d278068df46eaa4c3e6ec74a332b14728dd0a5b858b42c266f081fd8dbf2` |
| Замеры | `debug_measure_results` | `a0e4c479090b9914c714113ef24f3408179f385be02eff9f5b20cec287ea26d2` |
| Замеры | `debug_measure_start` | `961227f5b976ec2d5310c2a9d81029a961ddb4e32fd30e9b9710223895931c8e` |
| Замеры | `debug_measure_stop` | `39327bcee1314331284f79891e1a5c033cab6b168679fded0669203943fb831d` |

<details>
<summary>Снимок 37 входных схем на двух протоколах</summary>

```json
{
  "close_1c_session": {"properties":{},"title":"close_1c_sessionArguments","type":"object"},
  "debug_attach": {"additionalProperties":false,"properties":{"target_type":{"description":"Select the server context. Omit for client code.","enum":["ServerEmulation"],"type":"string"}},"type":"object"},
  "debug_clear_breakpoint": {"additionalProperties":false,"properties":{},"type":"object"},
  "debug_continue": {"additionalProperties":false,"properties":{},"type":"object"},
  "debug_detach": {"additionalProperties":false,"properties":{},"type":"object"},
  "debug_get_call_stack": {"additionalProperties":false,"properties":{},"type":"object"},
  "debug_get_variables": {"additionalProperties":false,"properties":{},"type":"object"},
  "debug_measure_clear": {"additionalProperties":false,"properties":{"measurement_id":{"description":"If supplied, reject stale requests for another measurement.","format":"uuid","type":"string"}},"type":"object"},
  "debug_measure_compare": {"additionalProperties":false,"properties":{"after_id":{"format":"uuid","type":"string"},"before_id":{"format":"uuid","type":"string"},"limit":{"maximum":200,"minimum":1,"type":"integer"},"offset":{"minimum":0,"type":"integer"}},"required":["before_id","after_id"],"type":"object"},
  "debug_measure_delete": {"additionalProperties":false,"properties":{"measurement_id":{"format":"uuid","type":"string"}},"required":["measurement_id"],"type":"object"},
  "debug_measure_extend": {"additionalProperties":false,"properties":{"measurement_id":{"format":"uuid","type":"string"},"timeout_seconds":{"maximum":86400,"minimum":1,"type":"integer"}},"required":["measurement_id","timeout_seconds"],"type":"object"},
  "debug_measure_list": {"additionalProperties":false,"properties":{"limit":{"maximum":100,"minimum":1,"type":"integer"},"offset":{"minimum":0,"type":"integer"}},"type":"object"},
  "debug_measure_pin": {"additionalProperties":false,"properties":{"measurement_id":{"format":"uuid","type":"string"},"pinned":{"type":"boolean"}},"required":["measurement_id","pinned"],"type":"object"},
  "debug_measure_recover": {"additionalProperties":false,"properties":{"measurement_id":{"format":"uuid","type":"string"}},"required":["measurement_id"],"type":"object"},
  "debug_measure_results": {"additionalProperties":false,"properties":{"exclude_object_id":{"format":"uuid","type":"string"},"limit":{"maximum":200,"minimum":1,"type":"integer"},"measurement_id":{"description":"If supplied, reject stale requests for another measurement.","format":"uuid","type":"string"},"object_id":{"format":"uuid","type":"string"},"offset":{"minimum":0,"type":"integer"},"server_calls_only":{"type":"boolean"},"sort_by":{"enum":["total_ms","self_ms","count","line"],"type":"string"},"target_type":{"enum":["ManagedClient","Client","Server","ServerEmulation"],"type":"string"}},"type":"object"},
  "debug_measure_start": {"additionalProperties":false,"properties":{"include_server":{"type":"boolean"},"scenario":{"maxLength":256,"type":"string"},"timeout_seconds":{"maximum":86400,"minimum":1,"type":"integer"}},"type":"object"},
  "debug_measure_stop": {"additionalProperties":false,"properties":{"measurement_id":{"description":"If supplied, reject stale requests for another measurement.","format":"uuid","type":"string"}},"type":"object"},
  "debug_set_breakpoint": {"additionalProperties":false,"properties":{"line":{"minimum":1,"type":"integer"},"object_id":{"format":"uuid","type":"string"}},"required":["object_id","line"],"type":"object"},
  "debug_status": {"additionalProperties":false,"properties":{"target_type":{"description":"Select the server context. Omit for client code.","enum":["ServerEmulation"],"type":"string"}},"type":"object"},
  "debug_wait_for_stop": {"additionalProperties":false,"properties":{},"type":"object"},
  "execute_code": {"properties":{"code":{"minLength":1,"title":"Code","type":"string"},"execution_context":{"default":"server","enum":["server","client"],"title":"Execution Context","type":"string"}},"required":["code"],"title":"execute_codeArguments","type":"object"},
  "execute_code_operation": {"properties":{"code":{"minLength":1,"title":"Code","type":"string"},"execution_context":{"default":"server","enum":["server","client"],"title":"Execution Context","type":"string"},"request_id":{"maxLength":128,"minLength":1,"title":"Request Id","type":"string"},"wait_timeout_ms":{"default":0,"maximum":30000,"minimum":0,"title":"Wait Timeout Ms","type":"integer"}},"required":["request_id","code"],"title":"execute_code_operationArguments","type":"object"},
  "execute_query": {"properties":{"include_schema":{"anyOf":[{"type":"boolean"},{"type":"null"}],"default":false,"title":"Include Schema"},"limit":{"anyOf":[{"maximum":1000,"minimum":1,"type":"integer"},{"type":"null"}],"default":100,"title":"Limit"},"params":{"anyOf":[{"additionalProperties":true,"type":"object"},{"type":"null"}],"default":null,"title":"Params"},"query":{"minLength":1,"title":"Query","type":"string"}},"required":["query"],"title":"execute_queryArguments","type":"object"},
  "find_references_to_object": {"$defs":{"MetaFilter":{"description":"Sub-model for meta_filter parameter of find_references_to_object.\n\nAllows filtering metadata objects by exact names or by name mask.\nIf names is provided, name_mask is ignored.","properties":{"name_mask":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"description":"Маска для поиска по имени или синониму (регистронезависимый)","title":"Name Mask"},"names":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"description":"Список точных имён объектов метаданных (например, ['Документ.РеализацияТоваровУслуг'])","title":"Names"}},"title":"MetaFilter","type":"object"}},"properties":{"limit_hits":{"default":200,"maximum":10000,"minimum":1,"title":"Limit Hits","type":"integer"},"limit_per_meta":{"default":20,"maximum":1000,"minimum":1,"title":"Limit Per Meta","type":"integer"},"meta_filter":{"anyOf":[{"$ref":"#/$defs/MetaFilter"},{"type":"null"}],"default":null,"title":"Meta Filter"},"search_scope":{"items":{"type":"string"},"minItems":1,"title":"Search Scope","type":"array"},"target_object_description":{"additionalProperties":true,"title":"Target Object Description","type":"object"},"timeout_budget_sec":{"default":30,"maximum":300,"minimum":5,"title":"Timeout Budget Sec","type":"integer"}},"required":["target_object_description","search_scope"],"title":"find_references_to_objectArguments","type":"object"},
  "get_access_rights": {"properties":{"metadata_object":{"minLength":1,"title":"Metadata Object","type":"string"},"rights_filter":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Rights Filter"},"roles_filter":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Roles Filter"},"user_name":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"User Name"}},"required":["metadata_object"],"title":"get_access_rightsArguments","type":"object"},
  "get_bsl_syntax_help": {"properties":{"content_page":{"default":1,"minimum":1,"title":"Content Page","type":"integer"},"keywords":{"items":{"type":"string"},"minItems":1,"title":"Keywords","type":"array"},"limit":{"default":100,"maximum":300,"minimum":1,"title":"Limit","type":"integer"},"match":{"default":"all","enum":["all","any"],"title":"Match","type":"string"},"offset":{"default":0,"maximum":1000000,"minimum":0,"title":"Offset","type":"integer"}},"required":["keywords"],"title":"get_bsl_syntax_helpArguments","type":"object"},
  "get_channel_status": {"additionalProperties":false,"properties":{},"type":"object"},
  "get_event_log": {"properties":{"application":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Application"},"comment_contains":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Comment Contains"},"computer":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Computer"},"data":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Data"},"end_date":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"End Date"},"events":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Events"},"levels":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Levels"},"limit":{"default":100,"maximum":1000,"minimum":1,"title":"Limit","type":"integer"},"link":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Link"},"metadata_type":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Metadata Type"},"object_description":{"anyOf":[{"additionalProperties":true,"type":"object"},{"type":"null"}],"default":null,"title":"Object Description"},"same_second_offset":{"default":0,"maximum":10000,"minimum":0,"title":"Same Second Offset","type":"integer"},"session":{"anyOf":[{"items":{"type":"integer"},"type":"array"},{"type":"null"}],"default":null,"title":"Session"},"start_date":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Start Date"},"transaction_status":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Transaction Status"},"user":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"User"}},"title":"get_event_logArguments","type":"object"},
  "get_link_of_object": {"properties":{"object_description":{"additionalProperties":true,"title":"Object Description","type":"object"}},"required":["object_description"],"title":"get_link_of_objectArguments","type":"object"},
  "get_metadata": {"properties":{"attribute_mask":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Attribute Mask"},"extension_name":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Extension Name"},"filter":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Filter"},"limit":{"default":100,"maximum":1000,"minimum":1,"title":"Limit","type":"integer"},"meta_type":{"anyOf":[{"type":"string"},{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Meta Type"},"name_mask":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Name Mask"},"offset":{"default":0,"maximum":1000000,"minimum":0,"title":"Offset","type":"integer"},"sections":{"anyOf":[{"items":{"type":"string"},"type":"array"},{"type":"null"}],"default":null,"title":"Sections"},"types_limit":{"anyOf":[{"maximum":200,"minimum":1,"type":"integer"},{"type":"null"}],"default":null,"title":"Types Limit"},"types_offset":{"anyOf":[{"maximum":1000000,"minimum":0,"type":"integer"},{"type":"null"}],"default":null,"title":"Types Offset"}},"title":"get_metadataArguments","type":"object"},
  "get_object_by_link": {"properties":{"link":{"minLength":1,"title":"Link","type":"string"}},"required":["link"],"title":"get_object_by_linkArguments","type":"object"},
  "get_operation": {"properties":{"operation_id":{"title":"Operation Id","type":"string"}},"required":["operation_id"],"title":"get_operationArguments","type":"object"},
  "get_operation_by_request_id": {"additionalProperties":false,"properties":{"request_id":{"maxLength":128,"minLength":1,"title":"Request Id","type":"string"}},"required":["request_id"],"type":"object"},
  "get_screenshot": {"$defs":{"HighlightRectItem":{"properties":{"height":{"maximum":32767,"minimum":1,"title":"Height","type":"integer"},"width":{"maximum":32767,"minimum":1,"title":"Width","type":"integer"},"x":{"maximum":32767,"minimum":0,"title":"X","type":"integer"},"y":{"maximum":32767,"minimum":0,"title":"Y","type":"integer"}},"required":["x","y","width","height"],"title":"HighlightRectItem","type":"object"},"HighlightRectsParam":{"items":{"$ref":"#/$defs/HighlightRectItem"},"title":"HighlightRectsParam","type":"array"},"RegionParams":{"properties":{"height":{"description":"Height of the region in original pixels","maximum":32767,"minimum":1,"title":"Height","type":"integer"},"width":{"description":"Width of the region in original pixels","maximum":32767,"minimum":1,"title":"Width","type":"integer"},"x":{"description":"X offset from client-area top-left in original pixels","maximum":32767,"minimum":0,"title":"X","type":"integer"},"y":{"description":"Y offset from client-area top-left in original pixels","maximum":32767,"minimum":0,"title":"Y","type":"integer"}},"required":["x","y","width","height"],"title":"RegionParams","type":"object"}},"properties":{"form_name":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Form Name"},"highlight_rects":{"anyOf":[{"$ref":"#/$defs/HighlightRectsParam"},{"type":"null"}],"default":null,"title":"Highlight Rects"},"link":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Link"},"page_name":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Page Name"},"region":{"anyOf":[{"$ref":"#/$defs/RegionParams"},{"type":"null"}],"default":null},"scale_percent":{"default":100,"maximum":200,"minimum":10,"title":"Scale Percent","type":"integer"},"show_grid":{"default":false,"title":"Show Grid","type":"boolean"},"target":{"anyOf":[{"const":"toolkit","type":"string"},{"type":"null"}],"default":null,"title":"Target"}},"title":"get_screenshotArguments","type":"object"},
  "list_channels": {"additionalProperties":false,"properties":{},"type":"object"},
  "restart_1c_session": {"properties":{},"title":"restart_1c_sessionArguments","type":"object"},
  "set_approval_mode": {"additionalProperties":false,"properties":{"mode":{"enum":["deny","ask"],"type":"string"}},"required":["mode"],"type":"object"}
}
```

</details>
