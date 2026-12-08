# 回归执行手册

## 1. 执行前准备

### 1.1 固定环境

每轮开始前生成环境清单，至少记录：

- Docker 镜像名称与不可变 digest。
- PostgreSQL/Kingbase 完整小版本。
- 兼容模式；V9R2/V9R3/V9R4 的代表模式一旦固定不得随结果更改。
- 编译页大小，必须同时用 `SHOW block_size` 或数据库等价参数核实。
- 数据库编码、排序规则、时区。
- 普通/TDE 二进制 SHA-256 和构建命令。
- 数据目录、表空间、钱包 fixture 的只读快照路径。

不要把容器环境变量、连接串、密码或钱包内容直接复制进报告。

### 1.2 构建

在源码根目录执行：

```bash
go build -o /tmp/pg2sql-regression/bin/pg2sql-free ./cmd/pg2sql
go build -tags tde -o /tmp/pg2sql-regression/bin/pg2sql-tde ./cmd/pg2sql
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
go vet -tags tde ./...
go test -tags tde ./...
```

交叉构建：

```bash
GOOS=linux GOARCH=amd64 go build -o /tmp/pg2sql-regression/bin/pg2sql-linux-x86_64 ./cmd/pg2sql
GOOS=linux GOARCH=arm64 go build -o /tmp/pg2sql-regression/bin/pg2sql-linux-aarch64 ./cmd/pg2sql
GOOS=linux GOARCH=amd64 go build -tags tde -o /tmp/pg2sql-regression/bin/pg2sql-tde-linux-x86_64 ./cmd/pg2sql
GOOS=linux GOARCH=arm64 go build -tags tde -o /tmp/pg2sql-regression/bin/pg2sql-tde-linux-aarch64 ./cmd/pg2sql
```

记录每个二进制的 SHA-256。测试过程中不得重新构建并复用同一 `case_id`。

## 2. 黄金数据准备

1. 在指定版本、模式和页大小的在线实例中创建确定性 fixture。
2. 数据必须覆盖 `common-cases.md` 的类型、Schema、TOAST、大对象和故障场景。
3. 大文本使用不可压缩内容，并先通过存储元数据确认确实进入目标 TOAST 形态；重复同一字符串可能压缩内联，不能作为 TOAST 证据。
4. 执行 `CHECKPOINT`，停止实例，形成一致性只读快照。
5. 在线保存每张表的行数、列类型、关键列聚合值和规范化 COPY 快照，作为回灌比较基线。
6. 快照和输出不得使用真实业务密码或真实钱包密钥。

## 3. 离线导出

容器内以 root 运行 pg2sql，PGDATA 只读挂载，避免宿主机用户无法读取 root-owned 文件。命令模板：

```bash
pg2sql-tde \
  --datadir /readonly/pgdata \
  --db-oid "$DB_OID" \
  --table-name public.fixture \
  --sql \
  --ddl \
  --full-schema \
  --report \
  --checksum md5 \
  --import-script auto \
  -o /work/out/
```

分别执行 SQL、CSV、text；不要假设一次命令可以同时生成三种格式。串行基线完成后，再以相同输入执行 `--parallel 4` 和 `--jobs 4`。

TDE 附加参数按场景选择：

```bash
--wallet-dir /readonly/pgdata/.wallet
--wallet-password "$SYNTHETIC_WALLET_PASSWORD"
--enckey "$SYNTHETIC_TABLE_KEY"
```

密钥只能通过临时环境变量或受限文件注入。写入日志前必须脱敏；不要把含密钥的命令行原样归档。

## 4. 回灌与比较

1. 在相同版本、模式、页大小的空库中回放 Schema 和数据。
2. 对每张表比较：
   - 源行数、导出行数、回灌行数。
   - 字段顺序、类型 OID/类型名、长度和精度。
   - 两个方向的 `EXCEPT ALL` 结果均为 0。
   - 关键列的聚合校验和一致。
3. SQL 回灌使用对应客户端；CSV 使用 `\copy` 并显式列清单；text 使用约定分隔符。
4. 对有顺序保证的导出模式比较文件或规范化行序；对并行分页模式先比较行集合，再单独验证文档承诺的保序规则。
5. 对 report、checksum 和导入脚本不仅检查“存在”，还要重算并核对内容。

## 5. TDE 专项流程

1. 在线实例加载 `sysencrypt`，创建合成表密钥和钱包密码。
2. 建立加密表、加密表空间表、明文对照表和不可压缩 TOAST 样本。
3. 停止实例并复制数据文件、`_enc`、`.wallet`、表空间软链目标到一致性快照。
4. 验证自动钱包发现、显式 `--wallet-dir`、`--enckey` 回退和密钥优先级。
5. 对 V8 验证主表/TOAST 共用密钥的真实布局；对 V9 验证逐关系独立密钥。
6. 在独立副本上执行错密钥、缺 `_enc`、损坏钱包和截断文件测试，不修改原始快照。
7. 解密结果必须与在线黄金快照逐值一致；完整性报告不得出现未解释的 `toast_missing` 或 `toast_undecryptable`。

## 6. Docker 缺陷复测

按 `docker-defect-cases.md` 逐项执行：

- DKR-001 至 DKR-008 使用真实 PG12/PG18 数据目录。
- DKR-009/010 使用独立输出目录和预设权限文件。
- DKR-011/012 只在一次性副本上破坏 ItemId/hint bit，并分别测试无 CLOG 与有 CLOG。
- 每个损坏实验记录原始文件和副本的 SHA-256、修改偏移、预期与实际结果。

## 7. 结果目录

默认放在源码包之外：

```text
/tmp/pg2sql-regression/<run-id>/
  environment.md
  matrix-results.csv
  <case-id>/
    fixture.sql
    golden/
    export-sql/
    export-csv/
    export-text/
    import/
    logs/
    report.json
    checksums.txt
```

不得把运行结果、真实钱包或临时密钥提交进源码包。`regression/` 只保留规范、矩阵和模板。

## 8. 状态判定

| 状态 | 含义 |
|---|---|
| PASS | 所有断言满足，证据完整 |
| FAIL | 任一断言不满足，包括静默丢行、错权限、panic、错误成功 |
| SKIP | 未执行；必须写阻塞原因，不计入通过 |
| LIMITATION | 已验证的是已声明限制，不代表功能通过 |
| NOT_RUN | 尚未执行 |

补充规则：

- 进程返回 0 但数据错、行数少、权限扩大或报告完整性失败，仍为 `FAIL`。
- 负向用例按预期返回错误且没有危险产物，才可判 `PASS`。
- 错钱包密码仅告警并继续是当前已声明行为；验证告警和正确解密结果，不误判为失败。
- 无密钥导出加密页不得出现“成功的乱码”；若返回 0 行且未明确报告密钥/布局错误，判 `FAIL`。
- 任一 P0 用例失败，整个矩阵不得标记为全量通过。

## 9. 汇总报告

最终报告至少给出：

- 计划组合数、执行组合数、PASS/FAIL/SKIP/LIMITATION 数。
- 每个失败项的环境、用例 ID、日志路径和缺陷编号。
- 普通 33 组与 TDE 27 组分别统计，不能合并后掩盖某一测试面缺失。
- 二进制 SHA-256、镜像 digest、执行时间。
- 明确区分真实数据库复现、受控损坏复现和未测试项。
