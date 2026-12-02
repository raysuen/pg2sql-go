#!/usr/bin/env bash
# 60 组批量驱动：并发 2，跳过 results.csv 已 PASS 的组。
ROOT=/tmp/pg2sql-regress
RESULTS=$ROOT/results/results.csv
touch "$RESULTS"
IMG86=kingbase_v008r006c009b0014_single_arm:v1
IMG91=kingbase_v009r001c010b0004_single_arm:v1
IMG92=kingbase_v009r002c016b0006_single_aarch64:v1
IMG93=kingbase_v009r003c018b0003_single_arm:v1

# 记录 BLOCKED（只写一次）
while IFS='|' read -r c reason; do
  grep -q "^$c," "$RESULTS" || echo "$c,-,-,-,-,BLOCKED,$reason" >> "$RESULTS"
done <<'EOF'
N-PG12-16K|官方 postgres:12 镜像固定 8K，无法构建 16K/32K
N-PG12-32K|官方 postgres:12 镜像固定 8K，无法构建 16K/32K
N-PG18-16K|官方 postgres:18 镜像固定 8K，无法构建 16K/32K
N-PG18-32K|官方 postgres:18 镜像固定 8K，无法构建 16K/32K
N-KB-V9R4-REP-8K|无 V9R4 镜像
N-KB-V9R4-REP-16K|无 V9R4 镜像
N-KB-V9R4-REP-32K|无 V9R4 镜像
T-KB-V9R4-REP-8K|无 V9R4 镜像
T-KB-V9R4-REP-16K|无 V9R4 镜像
T-KB-V9R4-REP-32K|无 V9R4 镜像
EOF

CASES="
N-PG12-8K|pg|postgres:12|postgres|8|0
N-PG18-8K|pg|postgres:18|postgres|8|0
N-KB-V8R6-ORA-8K|kb|$IMG86|oracle|8|0
N-KB-V8R6-ORA-16K|kb|$IMG86|oracle|16|0
N-KB-V8R6-ORA-32K|kb|$IMG86|oracle|32|0
N-KB-V8R6-PG-8K|kb|$IMG86|postgres|8|0
N-KB-V8R6-PG-16K|kb|$IMG86|postgres|16|0
N-KB-V8R6-PG-32K|kb|$IMG86|postgres|32|0
N-KB-V8R6-MYSQL-8K|kb|$IMG86|mysql|8|0
N-KB-V8R6-MYSQL-16K|kb|$IMG86|mysql|16|0
N-KB-V8R6-MYSQL-32K|kb|$IMG86|mysql|32|0
N-KB-V9R1-ORA-8K|kb|$IMG91|oracle|8|0
N-KB-V9R1-ORA-16K|kb|$IMG91|oracle|16|0
N-KB-V9R1-ORA-32K|kb|$IMG91|oracle|32|0
N-KB-V9R1-PG-8K|kb|$IMG91|postgres|8|0
N-KB-V9R1-PG-16K|kb|$IMG91|postgres|16|0
N-KB-V9R1-PG-32K|kb|$IMG91|postgres|32|0
N-KB-V9R1-MYSQL-8K|kb|$IMG91|mysql|8|0
N-KB-V9R1-MYSQL-16K|kb|$IMG91|mysql|16|0
N-KB-V9R1-MYSQL-32K|kb|$IMG91|mysql|32|0
N-KB-V9R2-REP-8K|kb|$IMG92|postgres|8|0
N-KB-V9R2-REP-16K|kb|$IMG92|postgres|16|0
N-KB-V9R2-REP-32K|kb|$IMG92|postgres|32|0
N-KB-V9R3-REP-8K|kb|$IMG93|mysql|8|0
N-KB-V9R3-REP-16K|kb|$IMG93|mysql|16|0
N-KB-V9R3-REP-32K|kb|$IMG93|mysql|32|0
T-KB-V8R6-ORA-8K|kb|$IMG86|oracle|8|1
T-KB-V8R6-ORA-16K|kb|$IMG86|oracle|16|1
T-KB-V8R6-ORA-32K|kb|$IMG86|oracle|32|1
T-KB-V8R6-PG-8K|kb|$IMG86|postgres|8|1
T-KB-V8R6-PG-16K|kb|$IMG86|postgres|16|1
T-KB-V8R6-PG-32K|kb|$IMG86|postgres|32|1
T-KB-V8R6-MYSQL-8K|kb|$IMG86|mysql|8|1
T-KB-V8R6-MYSQL-16K|kb|$IMG86|mysql|16|1
T-KB-V8R6-MYSQL-32K|kb|$IMG86|mysql|32|1
T-KB-V9R1-ORA-8K|kb|$IMG91|oracle|8|1
T-KB-V9R1-ORA-16K|kb|$IMG91|oracle|16|1
T-KB-V9R1-ORA-32K|kb|$IMG91|oracle|32|1
T-KB-V9R1-PG-8K|kb|$IMG91|postgres|8|1
T-KB-V9R1-PG-16K|kb|$IMG91|postgres|16|1
T-KB-V9R1-PG-32K|kb|$IMG91|postgres|32|1
T-KB-V9R1-MYSQL-8K|kb|$IMG91|mysql|8|1
T-KB-V9R1-MYSQL-16K|kb|$IMG91|mysql|16|1
T-KB-V9R1-MYSQL-32K|kb|$IMG91|mysql|32|1
T-KB-V9R2-REP-8K|kb|$IMG92|postgres|8|1
T-KB-V9R2-REP-16K|kb|$IMG92|postgres|16|1
T-KB-V9R2-REP-32K|kb|$IMG92|postgres|32|1
T-KB-V9R3-REP-8K|kb|$IMG93|mysql|8|1
T-KB-V9R3-REP-16K|kb|$IMG93|mysql|16|1
T-KB-V9R3-REP-32K|kb|$IMG93|mysql|32|1
"

run_one(){ # c|fam|img|mode|bk|tde
  IFS='|' read -r c fam img mode bk tde <<<"$1"
  grep -q "^$c,.*,PASS," "$RESULTS" && { echo "SKIP(pass) $c"; return; }
  echo "START $c"
  CASE=$c FAMILY=$fam IMAGE=$img MODE=$mode BK=$bk TDE=$tde timeout 3600 bash "$ROOT/run_case.sh" >"$ROOT/results/logs/$c.run.log" 2>&1
  echo "DONE $c -> $(grep "^$c," "$RESULTS" | tail -1 | cut -d, -f6)"
}

running=0
pids=()
for c in $CASES; do
  [ -z "$c" ] && continue
  run_one "$c" &
  pids+=($!)
  running=$((running+1))
  if [ $running -ge 2 ]; then wait -n; running=$((running-1)); fi
done
wait
echo BATCH_DONE
sort "$RESULTS"
