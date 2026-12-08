# pg2sql v1.4.6 全版本回归报告（第十二/十三轮修复）

日期：2026-12-03（执行窗口 09:56–10:02，UTC+8）
轮次标识：`regress-2026-12-03T0956+0800`
范围：数据导出链路（解析、目录扫描、TDE、大对象、报告、导入脚本）。
本轮二进制包含 v1.4.5 发布包之后的第十二轮（P1-1..P1-5、P2-2/3/4/5/9/11/12/13、S3、S9）
与第十三轮（R1：vacuum 后 LP_REDIRECT 行指针语义）数据导出修复（受测工作树版本字符串为
1.4.5；本次发布重打包为 1.4.6）。

> 发布说明：回归在版本字符串为 1.4.5 的工作树上执行；v1.4.6 为版本号 +0.0.1、
> gofmt 空白与文档同步后的重打包，数据导出逻辑与受测工作树一致。
> `results.csv` 的 build_sha256 记录的是实际受测二进制指纹。

## 1. 结论

60 组矩阵：**PASS 50 / BLOCKED 10 / FAIL 0**，无未说明的 SKIP。

- 普通 33 组：26 PASS、7 BLOCKED（PG12/PG18 的 16K/32K、V9R4 ×3）。
- TDE 27 组：24 PASS、3 BLOCKED（V9R4 ×3）。
- 每组均有真实执行证据：源库在线 COPY 快照 → 停机复制数据目录 → 宿主离线导出 →
  第二集群 `import_all.sh` 回灌 → 同口径快照逐字节 `cmp`；50 组回灌全部一致。
- 本轮 TDE fixture 新增 `t_enc_hot`（50 行 update 后 vacuum，覆盖 LP_REDIRECT 页），
  全部 24 组 TDE 用例导出/回灌一致，锁定 v1.4.6 R1 修复。
- 第十二/十三轮修复未引入已覆盖测试面的回归；Docker 定向复验见第 6 节。

## 2. 方法

- 全流程离线：数据库只读快照与导出物均为临时副本，源目录校验和不变。
- 回灌比较基线：服务端 `COPY (SELECT * ... ORDER BY 1)` 数据 CSV、行数、
  `information_schema` 类型清单、大对象 `lo_get` md5。
- 每组附加校验：`--count` 数值对照、串行/并行 INSERT 一致性、分区父表无空壳数据文件
  （PG 与金仓 PG 模式）、TDE 免费版拒绝密文 + TDE 版加密表计数。
- 失败即复制 console/报告/快照 diff 到 `results/logs/`；本轮无失败。
- 并发 2，每组 `timeout 3600`；实际总耗时约 6 分钟（fixture 为小数据量冒烟集）。

## 3. 本轮受测二进制与镜像

受测二进制 SHA-256（aarch64 实机执行）：

| 构建 | SHA-256 |
|---|---|
| free | `3cff5fb267fa29616efca9754a88b37933cd07f4c145187dde5974b181c4afb0` |
| tde | `bcfda7c77b1a8a2a61d82887ab5ab21164a38fe09f0805a5efa6dbc6c91621f2` |

发布包二进制 SHA-256（版本字符串 1.4.6 + gofmt 空白重构建，逻辑同受测树）：

| 构建 | aarch64 | x86_64（交叉） |
|---|---|---|
| free | `03bf385ec28c500cc23c239232f264948101b0ddad75bd8a11a02300ce06547d` | `eef99afea9d80c0449a0b29e6f70b540c0307c7287c48fbe938ce4225784b808` |
| tde | `d021e286585a2b2f8c8dae7b8056682ae6da05e05d646944134a76416d16d130` | `c02dc87af68c14b355cbb535c8f7e8a9e7c16bad28211e109195e0d0916feb04` |

镜像摘要（本轮实际使用）：

| 镜像 | 摘要 |
|---|---|
| postgres:12 | `postgres@sha256:2f2a8c2a7d10862e7fba2602e304523554f9df8244c632dafe2628ccb398fb5c` |
| postgres:18 | `postgres@sha256:2ea8630df176ad090ec92136dee850397c5af8781e4bcf2e4162593691c61bbc` |
| 金仓 V8R6 | `kingbase_v008r006c009b0014_single_arm@sha256:164b80377521c12442e979700e1c043d822140cf3a6090c1682dd3d07019c097` |
| 金仓 V9R1 | `kingbase_v009r001c010b0004_single_arm@sha256:6cb9dd8112e40dd4677790f682426959e849cd8f9a04c63ad34c1d1eb1b7303c` |
| 金仓 V9R2 | `kingbase_v009r002c016b0006_single_aarch64@sha256:5497e6291bf6d6702c6b4e691f0a50f8ca5ca2d8096fc7fe59ff6c3a9a7eac63` |
| 金仓 V9R3 | `kingbase_v009r003c018b0003_single_arm@sha256:626df7d606da873f73b8fce2d9c77ccaa859cc1d52e80e3f0e3a453bf06c366d` |

## 4. 判定口径与矩阵

逐组判定沿用 `runbook.md`：快照逐字节一致 + `--count` 对照 + 串并行一致 + 回灌 rc=0
方可记 PASS。TDE 组另要求免费版拒绝密文、TDE 版加密表计数正确、报告判定非 fail。

普通模式 fixture：`base_pg.sql`（12 行，含分区）或 `base_kb.sql`（8 行，ORA/MySQL 模式）；
TDE 另加载 `tde.sql`（`t_enc` 3 行、`t_enc2` 2 行、`t_enc_hot` 50 行、
`t_plain` 1 行，合成密钥 `synthetic-regress-key`）。TDE 组快照行数 64（PG 模式为 68）。

### BLOCKED（10 组，按规则不得记 PASS）

- N-PG12-16K/32K、N-PG18-16K/32K：官方 postgres 镜像固定 8K 块，无法构建 16K/32K 实例。
- N/T-KB-V9R4-REP-8K/16K/32K：本地无 V9R4 镜像。

### LIMITATION（产品已声明限制，非缺陷）

- 视图离线不可反编译：`--full-schema` 仅输出视图占位与依赖清单；类型对照排除视图。
- 官方 PG 镜像仅 8K；V9R4 无镜像；V9R3 initdb 仅 mysql 模式；V9R2 无 mysql 模式。

## 5. 修复基线摘要（数据导出相关）

v1.4.5 发布前（第一~十一轮）已闭合项见历史记录。v1.4.5 发布包之后
（第十二/十三轮）新增修复：

- 可见性与分块（P1-1、P2-5、P2-9、P2-11、S3）：CLOG aborted 残留 xmin 复核；
  multixact 零 xid 成员判未决；TOAST 分块扫描回退按真实 THoff 步进；同页无 hint
  多行只记一次坏页；CLOG 页大小切换清空 multixact 缓存（持锁）。
- TDE 失败关闭（P1-2、S9、P2-13、R1）：空表/全删表返回"证据不足"告警而非错密钥硬失败；
  HOT 更新链元组接受 HEAP_ONLY/HOT_UPDATED 掩码；`--enckey` 成功后钱包错误不再否决导出；
  vacuum 后 LP_REDIRECT 按行指针偏移号（1 起）校验——修复 update+vacuum 加密表整页
  被拒无法导出（金仓 V9R2 实库复现，见第 6 节）。
- DDL/目录（P1-3、P2-2、P2-3、P2-12）：PG11+ INCLUDE 非键列 DDL 恢复；缺 CREATE TABLE
  与主键元数据缺失按实质缺表/结构降级告警；目录告警追加不覆盖。
- 导出/报告/脚本（P1-4、P1-5、P2-4）：函数/域/虚拟列/解码降级不再否决"过滤后空导出"
  的 fail 判定；.ddl 延迟到数据扫描成功后再落定（失败无残留）；含单引号文件名在
  \copy 与 -f 脚本中正确转义。

以上修复均有对应单元测试；全量 `go test`（含 `-tags tde`）、`-race`、`vet`、`gofmt -l`
全绿，六种构建通过。

## 6. 定向 Docker 复验（本轮修复面）

- PG12（P1-3/P1-5/P2-4）：INCLUDE 索引 DDL 输出并回灌成功；单表与 import_all 的
  `\copy`/`-f` 文件名含单引号转义通过 `sh -n` 与真实回灌；无临时文件残留。
- 金仓 V9R2 TDE（P1-2/S9/R1）：`t_hot`（50 行 update+vacuum）导出 rc=0、
  `--count`=50、报告 rows=50；`t_enc_empty`（全删+vacuum）导出 rc=0 且告警
  "未能取得足够多样本证据"、rows=0；均使用合成密钥，无真实密钥材料。
- R1 根因证据：V9R2 vacuum 页首行指针为 `LP_REDIRECT→51/52`（OffsetNumber），
  旧校验按字节偏移把 `off < headerEnd(56)` 判坏；修复后该页解密/校验/导出全通过，
  并已在 24 组 TDE 矩阵中固化为 `t_enc_hot` 用例。

## 7. 覆盖边界（如实声明）

- 60 组自动矩阵的 fixture 为保守类型集（varchar/text/numeric/bigint/date/timestamp/
  bytea/jsonb/int[]、分区、TOAST、大对象、TDE 加密表含 update+vacuum redirect 页）；
  不包含 char(n)、自定义 range/multirange、aclitem[]、几何/网络等扩展类型。
- 上述扩展类型由历史轮次定向 Docker 实库验证覆盖；本轮矩阵未扩展。
- `docker-defect-cases.md` 的 DKR 受控损坏集属于独立手动流程，本轮 60 组未重复执行；
  其中与数据导出直接相关的项已在前序轮次逐项复现、修复并验证。

## 8. 复跑方法

驱动与 fixture 随包保留：`regression/harness/`（run_case.sh、runner.sh、fixture/）。
部署布局：`$ROOT/bin/{pg2sql,pg2sql-tde}`、`$ROOT/fixture/*.sql`、`$ROOT/run_case.sh`、
`$ROOT/runner.sh`、`$ROOT/results/`（ROOT 默认 /tmp/pg2sql-regress，可改脚本头部）。
单组：`CASE=... FAMILY=pg|kb IMAGE=... MODE=postgres|oracle|mysql BK=8|16|32 TDE=0|1 bash run_case.sh`。
全量：`bash runner.sh`（并发 2，跳过已 PASS，BLOCKED 先写入）。
每组结束自动清理容器与工作目录；失败日志保留到 `results/logs/`。
注意：runner 会跳过 `results.csv` 中已 PASS 的组，重跑前应使用全新结果文件。

## 9. 安全与清理

- TDE fixture 使用合成密钥（`synthetic-regress-key`），不涉及真实钱包密钥材料；
  报告与结果文件不复现任何密钥材料。
- 回归结束后：reg-* 测试容器 0 个；匿名卷 prune 已回收；
  `/tmp/pg2sql-regress` 临时产物（二进制、工作目录、日志）已删除。
- 源码包 `regression/` 仅保留矩阵、结果、报告与可复跑 harness。
