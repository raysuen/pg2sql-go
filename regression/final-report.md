# pg2sql v1.4.5 全版本回归报告（第八~十一轮修复）

日期：2026-12-01（执行窗口 21:17–21:22，UTC+8）
轮次标识：`regress-2026-12-01T2117+0800`
范围：数据导出链路（解析、目录扫描、TDE、大对象、报告、导入脚本）。
本轮二进制包含 v1.4.4 发布包之后的第八~十一轮数据导出修复（受测工作树版本字符串为 1.4.4；本次发布重打包为 1.4.5）。

> 发布说明：回归在版本字符串为 v1.4.4 的工作树上执行；v1.4.5 为版本号 +0.0.1 与文档同步后的重打包，
> 数据导出逻辑与受测工作树一致。`results.csv` 的 build_sha256 记录的是实际受测二进制指纹。

## 1. 结论

60 组矩阵：**PASS 50 / BLOCKED 10 / FAIL 0**，无未说明的 SKIP。

- 普通 33 组：26 PASS、7 BLOCKED（PG12/PG18 的 16K/32K、V9R4 ×3）。
- TDE 27 组：24 PASS、3 BLOCKED（V9R4 ×3）。
- 每组均有真实执行证据：源库在线 COPY 快照 → 停机复制数据目录 → 宿主离线导出 →
  第二集群 `import_all.sh` 回灌 → 同口径快照逐字节 `cmp`；50 组回灌全部一致。
- 新增修复（自定义 range/multirange、bpchar 填充恢复）未引入已覆盖测试面的回归；
  其专项验证见第 6 节。

## 2. 方法

- 全流程离线：数据库只读快照与导出物均为临时副本，源目录校验和不变。
- 回灌比较基线：服务端 `COPY (SELECT * ... ORDER BY 1)` 数据 CSV、行数、
  `information_schema` 类型清单、大对象 `lo_get` md5。
- 每组附加校验：`--count` 数值对照、串行/并行 INSERT 一致性、分区父表无空壳数据文件
  （PG 与金仓 PG 模式）、TDE 免费版拒绝密文 + TDE 版加密表计数。
- 失败即复制 console/报告/快照 diff 到 `results/logs/`；本轮无失败。
- 并发 2，每组 `timeout 3600`；实际总耗时约 5.5 分钟（fixture 为小数据量冒烟集）。

## 3. 本轮受测二进制与镜像

二进制 SHA-256（含交叉构建）：

| 构建 | aarch64（实机执行） | x86_64（交叉） |
|---|---|---|
| free | `0063c52a1d6f0659dc9b392da98e807ea65368f35b481e83b446672f56e89092` | `83262c5f8af658172575f0fce5f69ac87ce0a7ace4fe3ac8b698ad1470e1ff1b` |
| tde | `e96b6dd41e7bad9f75d5f071da6384f09d52d42ce5a1790c3d3d244e080ed1e6` | `567bd8d7beeaf5600eb61d765bb3eac09b744b742a259f90c549a49111a29441` |

镜像与 digest：

- postgres:12 — `postgres@sha256:2f2a8c2a7d10862e7fba2602e304523554f9df8244c632dafe2628ccb398fb5c`
- postgres:18 — `postgres@sha256:2ea8630df176ad090ec92136dee850397c5af8781e4bcf2e4162593691c61bbc`
- Kingbase V8R6 — `kingbase_v008r006c009b0014_single_arm@sha256:164b80377521c12442e979700e1c043d822140cf3a6090c1682dd3d07019c097`
- Kingbase V9R1 — `kingbase_v009r001c010b0004_single_arm@sha256:6cb9dd8112e40dd4677790f682426959e849cd8f9a04c63ad34c1d1eb1b7303c`
- Kingbase V9R2 — `kingbase_v009r002c016b0006_single_aarch64@sha256:5497e6291bf6d6702c6b4e691f0a50f8ca5ca2d8096fc7fe59ff6c3a9a7eac63`
- Kingbase V9R3 — `kingbase_v009r003c018b0003_single_arm@sha256:626df7d606da873f73b8fce2d9c77ccaa859cc1d52e80e3f0e3a453bf06c366d`

V9R2/V9R3 代表模式与上一轮一致且固定：V9R2 = postgres，V9R3 = mysql。

## 4. 回归结果（60 组）

明细见 `results.csv`（每 case 一行；build_sha256 为本轮实际受测指纹）。

- 普通 26 PASS：PG12/PG18 各 8K；V8R6、V9R1 各 ORA/PG/MySQL × 8K/16K/32K；
  V9R2(pg)、V9R3(mysql) × 3 页大小。PG 与金仓 PG 模式组快照含分区表 `t_part`，
  叶子数据逐字节一致、父表无空壳数据文件。
- TDE 24 PASS：V8R6、V9R1 各 3 模式 × 3 页大小；V9R2(pg)、V9R3(mysql) × 3 页大小。
  同时验证未加密对照表 `t_plain` 与加密表 `t_enc`/`t_enc2`（合成密钥 fixture）、
  免费版拒绝密文、TDE 版 `--count` 加密表计数正确。
- 每组 PASS 校验项：snap_src、datadir、export rc=0、report、lo rc=0、lo file、
  count rc=0、serial==parallel、import_all rc=0、snap roundtrip、count 数值对照；
  PG 组另含 no parent shell、partition leaves；TDE 组另含 free rejects cipher、tde count=3。

### BLOCKED（10 组，按规则不得记 PASS）

- N-PG12-16K/32K、N-PG18-16K/32K：官方 postgres 镜像固定 8K 块，无法构建 16K/32K 实例。
- N/T-KB-V9R4-REP-8K/16K/32K：本地无 V9R4 镜像。

### LIMITATION（产品已声明限制，非缺陷）

- 视图离线不可反编译：`--full-schema` 仅输出视图占位与依赖清单；类型对照排除视图。
- 官方 PG 镜像仅 8K；V9R4 无镜像；V9R3 initdb 仅 mysql 模式；V9R2 无 mysql 模式。

## 5. 修复基线摘要（数据导出相关）

v1.4.4 发布前（第 1–7 轮）已闭合项见历史记录，主力包括：原子写出与源数据保护；
分区父表/叶子语义；CLOG 与 xmin 语义；atthasmissing 快速默认值；TOAST/大对象完整性；
catalog-json 持久化与目录扫描覆盖；导入脚本与辅助对象；金仓 `sys`/`mysql` 系统 schema 过滤等。

v1.4.4 发布包之后（第八~十一轮）新增修复：

- 逆向解析：name/nextval/外联 adbin 优先级/SAOP/char/numeric/time/userSchema；
  tsvector 字符集、短 datum 记账、pglz、TOAST 留痕、`t_hoff`、删列；
  尾列截断、import 排序、setconfig 对齐。
- 自定义 range/multirange 完整支持（目录动态类型定义、SQL 输出与 DDL 闭包）。
- bpchar 输出恢复保留 typmod 填充空格（第十一轮以 PG12/PG16/PG18 实库 COPY 取证，
  纠正第九轮误裁；数组路径本就保留填充，现标量与数组行为一致）。
- aclitem PG16+ 16 字节/`typalign='d'` 注释更正（行为按目录实测，无功能变化）。

以上修复均有对应单元测试；第十一轮后全量 `go test`（含 `-tags tde`）与 `-race` 全绿，
本轮回归前 `gofmt -l` 清洁、六种构建通过。

## 6. 覆盖边界（如实声明）

- 60 组自动矩阵的 fixture 为保守类型集（varchar/text/numeric/bigint/date/timestamp/
  bytea/jsonb/int[]、分区、TOAST、大对象、TDE 加密表）；不包含 char(n)、
  自定义 range/multirange、aclitem[]、几何/网络等扩展类型。
- 上述扩展类型由第十/十一轮定向 Docker 实库验证覆盖（PG12/PG16/PG18 原始字节比对与
  回灌一致），未纳入本轮自动矩阵；若需纳入，应扩展 `harness/fixture/` 后按同矩阵重跑。
- `docker-defect-cases.md` 的 DKR 受控损坏集属于独立手动流程，本轮 60 组未重复执行；
  其中与数据导出直接相关的项已在前序轮次逐项复现、修复并验证。

## 7. 复跑方法

驱动与 fixture 随包保留：`regression/harness/`（run_case.sh、runner.sh、fixture/）。
部署布局：`$ROOT/bin/{pg2sql,pg2sql-tde}`、`$ROOT/fixture/*.sql`、`$ROOT/run_case.sh`、
`$ROOT/runner.sh`、`$ROOT/results/`（ROOT 默认 /tmp/pg2sql-regress，可改脚本头部）。
单组：`CASE=... FAMILY=pg|kb IMAGE=... MODE=postgres|oracle|mysql BK=8|16|32 TDE=0|1 bash run_case.sh`。
全量：`bash runner.sh`（并发 2，跳过已 PASS，BLOCKED 先写入）。
每组结束自动清理容器与工作目录；失败日志保留到 `results/logs/`。
注意：runner 会跳过 `results.csv` 中已 PASS 的组，重跑前应使用全新结果文件。

## 8. 安全与清理

- TDE fixture 使用合成密钥（`synthetic-regress-key`），不涉及真实钱包密钥材料；
  报告与结果文件不复现任何密钥材料。
- 回归结束后：reg-* 测试容器 0 个；匿名卷 prune 回收 1.775 GB（41 → 0）；
  `/tmp/pg2sql-regress` 临时产物（二进制、工作目录、日志）已删除。
- 源码包 `regression/` 仅保留矩阵、结果、报告与可复跑 harness。
