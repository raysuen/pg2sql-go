# 普通全功能用例

适用对象：`matrix.csv` 中全部 33 个普通组合，以及 27 个 TDE 组合的未加密基线部分。TDE 组合还必须执行 `tde-cases.md`。

所有数据用例先建立在线黄金快照，再离线导出并回灌到同版本、同模式、同页大小的空库。判定以双向数据比较、字段类型比较和产物校验和为准，不以“命令返回 0”单独判定通过。

## A. 环境与基础导出

| ID | 测试内容 | 通过标准 |
|---|---|---|
| GEN-001 | 版本、构建标签、页大小、兼容模式、编码探测 | 版本和参数符合环境清单；免费/TDE 构建标识正确 |
| GEN-002 | 单文件路径模式与 `--datadir/--db-oid` 目录模式 | 两种模式行数、字段、值一致 |
| GEN-003 | SQL、CSV、text 三种格式 | 均能回灌；与黄金快照一致 |
| GEN-004 | stdout 数据通道与 stderr 诊断通道 | 重定向时 stdout 不被日志污染 |
| GEN-005 | 空表、单行表、仅有 NULL 的表 | 行数和 NULL 语义正确 |
| GEN-006 | 数据库编码自动探测及显式 `--encoding` | 中文、多字节字符和单字节高位数据无乱码 |
| GEN-007 | 未知编码参数 | 明确报错，不静默 Latin-1 回退 |
| GEN-008 | 时区、日期提示、会话头 | 目标环境输出与固定黄金文件一致 |

## B. 数据类型与值语义

| ID | 测试内容 | 通过标准 |
|---|---|---|
| DAT-001 | boolean、smallint、integer、bigint | 极值、0、负数逐值一致 |
| DAT-002 | numeric/decimal 不同精度与 scale | 无精度损失；尾零语义符合黄金快照 |
| DAT-003 | real、double precision、infinity、NaN | 按模式支持范围逐值一致 |
| DAT-004 | char、varchar、text、空字符串、前后空格 | 长度、空格、空串与 NULL 可区分 |
| DAT-005 | 内部 `"char"`、低位/高位字节、NUL | SQL 表达式可逆；CSV/text 的限制按文档明确判定 |
| DAT-006 | bytea、比特串 | 十六进制/转义结果逐字节一致 |
| DAT-007 | date、time、timestamp、timestamptz、interval | 时区、BC/无穷值、负 interval 不回退 |
| DAT-008 | UUID、OID、regclass、regtype 等 OID 家族 | 文本值及目标类型正确 |
| DAT-009 | json、jsonb | 结构、数值、键序处理与黄金快照一致 |
| DAT-010 | XML | 文本可逆，无截断 |
| DAT-011 | 数组：空数组、NULL 元素、字符串 `"NULL"`、嵌套数组 | NULL 与字符串 `"NULL"` 不混淆 |
| DAT-012 | 自定义下界数组 | 可逆或按已声明限制明确告警 |
| DAT-013 | enum、domain、复合类型及数组/域嵌套 | 类型链和值一致，不越过解析上限 |
| DAT-014 | 复合类型经历 DROP/ADD ATTRIBUTE | 老元组按物理槽位正确解码，不压缩错位 |
| DAT-015 | range、multirange、inet/cidr/macaddr | 边界和特殊值一致 |
| DAT-016 | 几何、TSVECTOR/TSQUERY 等扩展类型 | 按能力矩阵验证支持项；限制项不得伪 PASS |
| DAT-017 | 大字段内联、外联、压缩 | 无静默 NULL；长度和校验和一致 |
| DAT-018 | 多段大字段、跨页记录、短 datum | 段边界和尾页无丢行、截断 |
| DAT-019 | 确定性重复行与无主键表 | 重复行数量不减少，不依赖错误去重 |
| DAT-020 | Kingbase int16：int64 边界、`±10^18`、`±2^63`、28 位极值、数组 | 普通值与数组逐元素等于在线快照，不按标准 128 位补码误解 |

## C. 表结构与 Schema

| ID | 测试内容 | 通过标准 |
|---|---|---|
| SCH-001 | 普通表、临时表范围、继承表 | 支持范围内对象和行一致 |
| SCH-002 | RANGE/LIST/HASH 分区、多级分区、默认分区 | 叶子分区全部导出；父表与混合表清单正确 |
| SCH-003 | 空分区父表、单叶子父表 | 0 行或单文件行为符合约定 |
| SCH-004 | 列默认值、identity、生成列 | DDL 可回放，数据不重复计算导致偏差 |
| SCH-005 | 主键、唯一、CHECK、排除约束 | 约束语义保留 |
| SCH-006 | FK MATCH SIMPLE/FULL/PARTIAL | `confmatchtype` 不丢失 |
| SCH-007 | SET NULL/SET DEFAULT 指定列子集 | 不扩展为全部列 |
| SCH-008 | CHECK NO INHERIT | `connoinherit` 保留 |
| SCH-009 | 可延迟约束及约束触发器 | 触发器定义、参数、延迟属性不丢失 |
| SCH-010 | 普通触发器、事件触发器 | 支持范围内 DDL 完整且可回放 |
| SCH-011 | 视图、物化视图 | 支持范围内定义和依赖清单正确 |
| SCH-012 | 函数、过程、重载、参数模式 | PostgreSQL 支持版本可回放；金仓已知限制单独标注 |
| SCH-013 | sequence、自定义类型、域、注释 | 当前值/定义与依赖顺序正确 |
| SCH-018 | bigint/int16 序列极值、独立序列、IDENTITY、内置系统 schema 序列 | 定义与 setval 无精度损失；系统序列不被导出或重置 |
| SCH-014 | 用户/角色、成员关系、对象 owner、ACL | 权限与 owner 不丢失、不扩大 |
| SCH-015 | 扩展、操作符、排序规则 | 支持项可回放；不创建语法上非法的名字 |
| SCH-016 | 默认表空间与两个用户表空间 | 文件定位、列表和导出内容正确 |
| SCH-017 | `--ddl`、`--full-schema` 及 schema 对象过滤 | 输出类别、依赖顺序和已知限制符合能力矩阵 |

## D. 参数面与一致性

| ID | 测试内容 | 通过标准 |
|---|---|---|
| PAR-001 | `--fields` 单列、多列、不存在列 | 列顺序正确；非法列明确失败 |
| PAR-002 | `--limit`、`--limit 0` | 0 表示不限制；提前终止无 goroutine 卡死 |
| PAR-003 | `--batch-rows` 1、100、边界行数 | INSERT 批处理正确；deleted 行单独输出 |
| PAR-004 | `--parallel 1/4` | 行集合一致；页序规则有明确断言 |
| PAR-005 | `--jobs 1/4` 多表导出 | 每表文件正确；与串行输出按规则一致 |
| PAR-006 | `--parallel` 与 `--jobs` 组合 | 无竞态、死锁、交叉写文件 |
| PAR-007 | `--report`、`--checksum crc32/md5` | 行数、文件、字节数、checksum、页大小、编码准确 |
| PAR-008 | `--import-script none/auto/sql/csv` | 脚本内容、客户端和列清单正确，可执行 |
| PAR-009 | `--list-db`、`--list-tables-db/all` | 数据库、表、页大小、表空间信息正确 |
| PAR-010 | `--catalog-json` 单文件元数据模式 | JSON 可复现导出，不依赖在线实例 |
| PAR-011 | `--schema`、`--tables`、`--table-name` 多表 | 表集合正确，无漏表/重复表 |
| PAR-012 | `--all-tables` | 用户表完整；系统表导入风险按文档提示 |
| PAR-013 | `--progress` 串行与并行 | 页数/行数单调，最终 100%，管道输出不污染数据 |
| PAR-014 | 输出目录、具体文件、已存在文件 | 原子替换；保留既有文件权限；不覆盖源文件 |
| PAR-015 | `--large-objects -o <directory>` | 正常生成 `large_objects.sql`，不把输出目录误判为源目录 |
| PAR-016 | `--format binary` | 明确拒绝，不静默选择其他格式 |
| PAR-017 | 非法参数、缺失参数、重复输出目标 | 非零退出且错误可定位 |

## E. 大对象

| ID | 测试内容 | 通过标准 |
|---|---|---|
| LOB-001 | 小对象、2KB 边界、大对象 | 内容逐字节一致 |
| LOB-002 | 多个对象及 `--large-object-oids` 过滤 | OID 与数量正确 |
| LOB-003 | 非法/空 OID 过滤输入 | 不意外导出全部对象 |
| LOB-004 | NULL ACL | 不 panic；权限语义正确 |
| LOB-005 | ACL 含 PUBLIC、owner、WITH GRANT OPTION | grantee/grantor/privilege 顺序和选项正确 |
| LOB-006 | 大对象文件截断、尾部损坏 | 明确报告损坏，不静默接受 |
| LOB-007 | 导入脚本与 `lo_from_bytea` 回灌 | OID 重建策略明确，内容一致 |

## F. MVCC、损坏与故障注入

| ID | 测试内容 | 通过标准 |
|---|---|---|
| ERR-001 | 已提交、未提交、已删除、回滚行 | 只导出应可见行；deleted 统计准确 |
| BIT-001 | hint bit 已设置/未设置 | 正常数据均可正确判断可见性 |
| BIT-002 | 有/无 `--clog`、CLOG 水位 | 启用时恢复正确；缺失时不得静默丢行 |
| BAD-001 | ItemId 损坏导致 fallback，且无 hint bit/CLOG | 串行和并行均不得“成功导出 0 行”；应明确失败或完整性判 fail |
| BAD-002 | 页头、tuple 长度、字段越界 | 不 panic；报告损坏位置 |
| BAD-003 | 文件截断、缺失尾段、TOAST 段缺失 | 非成功完整性状态；不得静默 NULL |
| BAD-004 | 磁盘只读、输出目录不可写、磁盘满模拟 | 写盘错误明确返回，不留下伪装成功的文件 |
| BAD-005 | 源数据目录与输出目标冲突 | 拒绝覆盖源文件 |

## G. 构建与静态检查

| ID | 测试内容 | 通过标准 |
|---|---|---|
| BLT-001 | `go test ./...`、`go test -race ./...` | 全部通过 |
| BLT-002 | `go vet ./...`、`go vet -tags tde ./...` | 无告警 |
| BLT-003 | `go test -tags tde ./...` | 全部通过 |
| BLT-004 | `gofmt -l .` | 无未格式化文件 |
| BLT-005 | Linux amd64/arm64 普通与 TDE 构建 | 构建成功；版本与标签正确 |
| BLT-006 | Windows 交叉构建 | 构建成功 |
| BLT-007 | 免费版传入 `--enckey/--wallet-*` | 明确不支持；TDE 版正常识别 |
