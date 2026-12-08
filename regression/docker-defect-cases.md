# Docker 已确认缺陷回归用例

以下用例来自真实 PostgreSQL 12/18 数据目录验证，以及真实页面副本上的受控损坏实验。它们是 1.4.3 当前基线的必测回归项；“验收期望”描述修复后的正确行为，不代表当前版本已经通过。

## A. 真实数据库确认

| ID | 环境 | 复现要点 | 当前基线 | 验收期望 |
|---|---|---|---|---|
| DKR-001 | PG12、PG18 | 复合类型执行 DROP/ADD ATTRIBUTE 后写入老物理槽位 | 导出值错位/被截断 | 按物理 attnum 还原，逐值与在线快照一致 |
| DKR-002 | PG12、PG18 | 大对象元数据 ACL 为 NULL | nil pointer panic | 正常完成，ACL 保持 NULL 语义 |
| DKR-003 | PG12 | 大对象 ACL 一维数组含 lower bound | 少读 4 字节，真实 PUBLIC 权限丢失 | 正确定位元素区，grantee/grantor/权限完整 |
| DKR-004 | PG18 | 大对象仅授予 PUBLIC UPDATE | 输出 INSERT/DELETE，并错误加 WITH GRANT OPTION | 权限位顺序为 SELECT/UPDATE/INSERT/DELETE |
| DKR-005 | PG18 | FK MATCH FULL | DDL 降为 MATCH SIMPLE | 保留 MATCH FULL |
| DKR-006 | PG18 | FK SET NULL/DEFAULT 指定列子集 | 扩展为全部列 | 保留列子集 |
| DKR-007 | PG18 | CHECK NO INHERIT | DDL 丢失 NO INHERIT | 保留 `connoinherit` |
| DKR-008 | PG18 | 可延迟约束触发器 | CREATE TRIGGER 被跳过 | 输出完整、可回放的触发器定义 |
| DKR-009 | 通用 | 已存在的 `0600` 输出文件 | 原子替换后变为 `0644` | 保留既有文件权限 |
| DKR-010 | 通用 | `--large-objects -o <directory>` | 输出目录被自身冲突检查拒绝 | 正常写入 `<directory>/large_objects.sql` |
| DKR-014 | PG18 | 独立 `--full-schema` 导出两个 schema 下的同名枚举、枚举数组和函数 | 类型丢失 schema 限定，回灌可能绑定错误类型 | 参数和返回类型均输出对应 schema 的限定名及 `[]` 数组后缀 |
| DKR-015 | PG18 页面副本 | 将主堆 TOAST 外联指针的 `va_toastrelid` 改为其他关系 OID | 仍读取当前 TOAST 文件且报告无损坏 | 计为 TOAST 损坏并使 verdict 为 fail；干净副本保持完整 |
| DKR-016 | PG18 | 截断 `proargmodes` 数组的 `dim1`，尾部仍保留模式字节 | 截断模式被接受，可能生成错误 IN 参数签名 | 省略 CREATE FUNCTION，登记 `proc_signature_unresolved`；干净目录正常导出 |
| DKR-017 | Kingbase V8R6、V9R1 | `--full-schema` 读取 `pg_proc` 等 OID 位于物理第 1 列的 has-with-OID 目录 | 解析器额外前移 4 字节，函数及后续对象静默丢失 | 按实际物理列布局解析；用户函数参数、返回类型、schema 限定和函数体完整 |
| DKR-018 | Kingbase V9R1 | 导出 int16 的 int64 边界、`±10^18`、`±(2^63)` 与 28 位边界 | 按标准 128 位补码解码，边界值错误 | 逐值等于在线 COPY；普通 bigint 与 PG 序列不受影响 |
| DKR-019 | Kingbase V9R1 | 默认 bigint 序列与自定义 int16 序列边界，并检查 full-schema 清单 | 16 字节属性被截为 int64；系统 schema 序列被导出并可能被 setval | 序列定义和 setval 保留完整十进制精度；不导出内置系统 schema 序列 |
| DKR-020 | Kingbase V9R1 | 创建 `int16[]` 表并写入 int64 边界及 `±10^18`，导出 DDL 后回灌空库 | DDL 将数组降为 `numeric[]` | DDL 为 `int16[]`，数据与在线 COPY 一致，真实空库回灌成功 |
| DKR-021 | 通用 | 将唯一 `--catalog-json` 指定为 `-o` 或 `--report-file` 目标 | 唯一 catalog JSON 被输出或报告截断 | 两个冲突均被拒绝，catalog JSON 校验和保持不变 |
| DKR-022 | 通用 | 复用导出目录，本次所有条目失败或任务集为空 | 旧 `import_all.sh` 保留并可假成功 | 旧脚本替换为明确失败标记，执行返回非零且无数据步骤 |
| DKR-023 | 通用 | `--jobs > 1` 时多个 worker 产生解码降级计数 | 先完成的 worker 清零另一 worker 尚未读取的计数，或把共享计数挂到干净表 | worker 不单独收尾全局计数；全部结束后统一聚合登记， verdict 不得为 ok，干净表不得出现 value_decode_degraded |
| DKR-032 | Kingbase V9R1 页面副本 | 一张表含非法 UTF-8 字节，另一张表干净，`--jobs 2` 并行导出 | 降级证据被归到后完成的干净表 | 报告只登记批量聚合证据，不把共享计数错误归属到任何单表 |
| DKR-024 | Kingbase V9R1 | IDENTITY 使用非默认 START/INCREMENT/MIN/MAX/CACHE/CYCLE，导出后回灌空库并插入默认值 | 建表 DDL 丢失序列选项，仅 setval 无法恢复生成语义 | 完整输出选项；序列目录属性与在线一致；setval 后的 nextval 与在线黄金值一致 |
| DKR-025 | 通用 | 点名多张不存在的表，且没有任何成功表或辅助对象 | 报告仅 warn，调用方可能误判为部分成功 | verdict 为 fail，并保留每张表的 named_missing 证据 |
| DKR-026 | Kingbase V9R1 页面副本 | 截断 pg_namespace 堆后导出序列或 IDENTITY | namespace 无法解析时静默归入 public | 非零退出并明确指出 namespace OID，不生成误导性 DDL |
| DKR-027 | 通用 | catalog-json 单文件模式无法访问扩展系统目录 | 索引、序列属性、约束等扩展 DDL 被静默省略 | 输出明确警告并登记可机读 skip；不得伪装成完整恢复 |
| DKR-028 | 通用页面副本 | GBK/GB18030/UTF-8 列含非法或截断多字节序列 | 非法字节被近似替换但报告无降级证据 | 保留可审计输出，登记 value_decode_degraded，verdict 至少 warn |
| DKR-029 | 通用页面副本 | 数组头、NULL 位图、定长或变长元素区损坏 | 返回 hex 但未计入解码降级 | 原始字节完整保留，登记降级证据，正常数组与合法空数组不受影响 |
| DKR-030 | 通用页面副本 | TOAST 段文件含非零尾页残片 | 非零残片不计入 corruption | 记录 corruption 和文件信息，verdict 不得为 ok；纯零残片不误报 |
| DKR-031 | 通用 | 单表 DDL 路径存在跨表外键 | 外键静默省略 | 明确披露外键未导出并登记 foreign_key_unresolved；完整迁移模式不得误报 |
| DKR-033 | PG18 页面副本 | 复合类型第二列 text 的短 varlena 长度头由 `0d` 改为 `1f` | 可能输出部分复合记录或错误值 | 整 datum 输出原始十六进制，登记 value_decode_degraded，verdict 至少 warn；干净值仍为 `(7,hello)` |
| DKR-034 | 通用真实 PG12/PG18 | 单表与批量导入脚本分别导入已存在和不存在的目标库 | `psql -c` 不插值；改 stdin 后若丢失 `-At` 会误判库不存在；建库错误可能被后续命令掩盖 | 查询经 psql stdin 且使用 `-At`，建库启用 ON_ERROR_STOP；四条路径均正确执行，无误建库、无语法错误 |

## B. 受控损坏确认

| ID | 环境 | 复现要点 | 当前基线 | 验收期望 |
|---|---|---|---|---|
| DKR-011 | PG18 页面副本 | 破坏 ItemId 强制 fallback，清除 committed hint bit，不提供 CLOG | 串行和并行均成功导出 0 行 | 明确失败或完整性判 fail，不得静默丢行 |
| DKR-012 | 同一副本 | 提供正确 `--clog` | 可恢复真实行 | 继续恢复全部真实行，数量与内容一致 |
| DKR-013 | PG18 | 零参、多参及 INOUT/OUT 函数 | `proargtypes` 被误判畸形，函数省略 | 区分 `oidvector` 与 `oid[]`，完整导出参数模式、名称和类型 |

## C. 执行约束

1. DKR-001 至 DKR-010 必须使用真实数据库目录，不能用纯内存 mock 替代最终验收。
2. DKR-011/012 只能在一次性副本上修改；原始 PGDATA 必须只读挂载并保留校验和。
3. 损坏实验必须记录原始页、修改字节和副本校验和，确保结果可复现。
4. 不得把 DKR-011/012 描述成未损坏数据库的自然故障；它验证的是损坏检测与失败关闭。
5. 若当前版本仍存在缺陷，结果写 `FAIL` 并关联缺陷编号；不得用历史通过记录覆盖。
