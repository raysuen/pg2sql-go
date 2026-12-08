#!/usr/bin/env bash
# 单组回归驱动。env: CASE FAMILY(pg|kb) IMAGE MODE(postgres|oracle|mysql) BK TDE(0|1)
# 输出：一行 CSV 到 /tmp/pg2sql-regress/results/results.csv；失败日志复制到 results/logs/<case>/
set -u
: "${CASE:?}" ; : "${FAMILY:?}" ; : "${IMAGE:?}" ; : "${MODE:?}" ; : "${BK:?}" ; : "${TDE:?}"
ROOT=/tmp/pg2sql-regress
W=$ROOT/work/$CASE
BIN=$ROOT/bin/pg2sql
[ "$TDE" = "1" ] && BIN=$ROOT/bin/pg2sql-tde
FREE=$ROOT/bin/pg2sql
SOCK=/tmp
PORT=54321
RESULTS=$ROOT/results/results.csv
mkdir -p "$ROOT/results/logs" "$W/snap" "$W/out" "$W/out2" "$W/out_free" "$W/console"
FAILS=(); CHECKS=()

say(){ echo "[$CASE] $*"; }
fail(){ FAILS+=("$*"); say "FAIL: $*"; }

cleanup(){
  docker rm -f "$C" "${C}-imp" >/dev/null 2>&1
  if [ ${#FAILS[@]} -gt 0 ]; then
    mkdir -p "$ROOT/results/logs/$CASE-console"
    cp -r "$W/console/." "$ROOT/results/logs/$CASE-console/" 2>/dev/null
    cp "$W/out/report.json" "$ROOT/results/logs/$CASE-report.json" 2>/dev/null
    cp -r "$W/snap" "$ROOT/results/logs/$CASE-snap-src" 2>/dev/null
    cp -r "$W/snap_imp" "$ROOT/results/logs/$CASE-snap-imp" 2>/dev/null
    for f in "$W"/snap/*; do d=$(basename "$f"); diff "$f" "$W/snap_imp/$d" > "$ROOT/results/logs/$CASE-console/diff-$d.txt" 2>&1; done
    cp -r "$W/out" "$ROOT/results/logs/$CASE-out" 2>/dev/null
  fi
  [ "${KEEP:-0}" = "1" ] || rm -rf "$W" 2>/dev/null
}
trap cleanup EXIT

C="reg-${CASE}-$$"
IMP="${C}-imp"
# 金仓 initdb 模式名：pg / oracle / mysql（V8R6/V9R1/V9R2 实测）
KMODE=$MODE; [ "$KMODE" = postgres ] && KMODE=pg

# ---------- 源集群 ----------
start_src(){
  if [ "$FAMILY" = pg ]; then
    docker run -d --name "$C" -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_PASSWORD=x "$IMAGE" >/dev/null || { fail "docker run"; return 1; }
    for i in $(seq 1 60); do docker exec "$C" pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done
    docker exec "$C" pg_isready -U postgres >/dev/null 2>&1 || { fail "PG 未就绪"; return 1; }
    PGDATA_IN=$(docker exec "$C" sh -c 'echo $PGDATA')
    PSQL="docker exec -i $C psql -U postgres"
  else
    docker run -d --name "$C" -v "$W:/work" --entrypoint /bin/bash "$IMAGE" -c 'sleep infinity' >/dev/null || { fail "docker run"; return 1; }
    local ini="initdb -D /work/data -U system -A trust -E UTF8 --no-locale -m $KMODE --block-size=$BK"
    [ "$TDE" = "1" ] && ini="$ini -e sm4"
    docker exec -u kingbase "$C" bash -lc "$ini" >"$W/console/initdb.log" 2>&1 || { fail "initdb"; return 1; }
    if [ "$TDE" = "1" ]; then
      docker exec -u kingbase "$C" bash -lc "printf '\\nshared_preload_libraries=sysencrypt\\n' >> /work/data/kingbase.conf"
    fi
    docker exec -u kingbase "$C" bash -lc "sys_ctl -D /work/data -l /work/console/server.log -o '-p $PORT -c unix_socket_directories=$SOCK' start" >/dev/null 2>&1 \
      || { fail "sys_ctl start"; return 1; }
    for i in $(seq 1 60); do docker exec -u kingbase "$C" bash -lc "ksql -h $SOCK -p $PORT -U system -d test -Atc 'select 1'" >/dev/null 2>&1 && break; sleep 1; done
    PSQL="docker exec -i -u kingbase $C bash -lc 'ksql -h $SOCK -p $PORT -U system'"
  fi
}

sql_exec(){ # $1 = database, stdin SQL
  if [ "$FAMILY" = pg ]; then
    docker exec -i "$C" psql -v ON_ERROR_STOP=1 -U postgres -d "$1" -f - 
  else
    docker exec -i -u kingbase "$C" bash -lc "ksql -h $SOCK -p $PORT -U system -d $1 -v ON_ERROR_STOP=1 -f -"
  fi
}

load_fixture(){
  local db=$1 fix=$2
  if [ "$FAMILY" = pg ]; then
    docker exec "$C" psql -U postgres -d postgres -qc "create database $db" || return 1
    sql_exec "$db" < "$fix" >"$W/console/load.log" 2>&1
  else
    docker exec -u kingbase "$C" bash -lc "ksql -h $SOCK -p $PORT -U system -d test -c 'create database $db'" || return 1
    sql_exec "$db" < "$fix" >"$W/console/load.log" 2>&1
  fi
}

snap_src(){ # $1 destdir(host) $2 mode(src|imp) $3 db
  local dest=$1 db=$3 tbls="t_basic t_null t_toast" q
  [ "$FAMILY" = pg ] || [ "$MODE" = postgres ] && tbls="t_basic t_null t_toast t_part"
  [ "$TDE" = "1" ] && tbls="$tbls t_enc t_enc2 t_enc_hot t_plain"
  q="SET DateStyle=ISO; SET IntervalStyle=postgres; SET bytea_output=hex;"
  for t in $tbls; do
    q="$q COPY (SELECT * FROM r.$t ORDER BY 1) TO '/tmp/snap/$t.csv' WITH (FORMAT csv, NULL '\N');"
    q="$q COPY (SELECT count(*) FROM r.$t) TO '/tmp/snap/$t.cnt' WITH (FORMAT csv);"
  done
  q="$q COPY (SELECT table_name,column_name,data_type,coalesce(character_maximum_length,-1),coalesce(numeric_precision,-1),coalesce(numeric_scale,-1),is_nullable FROM information_schema.columns c JOIN pg_class k ON k.relname=c.table_name JOIN pg_namespace n ON n.oid=k.relnamespace AND n.nspname=c.table_schema WHERE c.table_schema='r' AND k.relkind IN ('r','p','t') ORDER BY 1,2) TO '/tmp/snap/types.csv' WITH (FORMAT csv);"

  local loq="COPY (SELECT md5(lo_get(oid)) FROM pg_largeobject_metadata ORDER BY 1) TO '/tmp/snap/lo.csv' WITH (FORMAT csv);"
  if [ "$FAMILY" = pg ] || [ "$2" = imp ]; then
    docker exec "$C" sh -c "rm -rf /tmp/snap && mkdir -p /tmp/snap && chmod 777 /tmp/snap"
    sql_exec "$db" <<<"$q $loq" >"$W/console/snap-$2.log" 2>&1 || true
    docker cp "$C:/tmp/snap/." "$dest/" 2>/dev/null
  else
    # 金仓：/tmp/snap 在容器内，同样 docker cp 取回
    docker exec -u kingbase "$C" bash -lc "rm -rf /tmp/snap && mkdir -p /tmp/snap"
    sql_exec "$db" <<<"$q $loq" >"$W/console/snap-$2.log" 2>&1 || true
    docker cp "$C:/tmp/snap/." "$dest/" 2>/dev/null
  fi
}

snap_imp(){ # 从导入集群取快照
  local dest=$1 db=regress t q tbls="t_basic t_null t_toast"
  [ "$FAMILY" = pg ] || [ "$MODE" = postgres ] && tbls="t_basic t_null t_toast t_part"
  [ "$TDE" = "1" ] && tbls="$tbls t_enc t_enc2 t_enc_hot t_plain"
  q="SET DateStyle=ISO; SET IntervalStyle=postgres; SET bytea_output=hex;"
  for t in $tbls; do
    q="$q COPY (SELECT * FROM r.$t ORDER BY 1) TO '/tmp/snap/$t.csv' WITH (FORMAT csv, NULL '\N');"
    q="$q COPY (SELECT count(*) FROM r.$t) TO '/tmp/snap/$t.cnt' WITH (FORMAT csv);"
  done
  q="$q COPY (SELECT table_name,column_name,data_type,coalesce(character_maximum_length,-1),coalesce(numeric_precision,-1),coalesce(numeric_scale,-1),is_nullable FROM information_schema.columns c JOIN pg_class k ON k.relname=c.table_name JOIN pg_namespace n ON n.oid=k.relnamespace AND n.nspname=c.table_schema WHERE c.table_schema='r' AND k.relkind IN ('r','p','t') ORDER BY 1,2) TO '/tmp/snap/types.csv' WITH (FORMAT csv);"
  q="$q COPY (SELECT md5(lo_get(oid)) FROM pg_largeobject_metadata ORDER BY 1) TO '/tmp/snap/lo.csv' WITH (FORMAT csv);"
  docker exec "$IMP" sh -c "rm -rf /tmp/snap && mkdir -p /tmp/snap && chmod 777 /tmp/snap"
  if [ "$FAMILY" = pg ]; then
    docker exec -i "$IMP" psql -v ON_ERROR_STOP=1 -U postgres -d "$db" -f - <<<"$q" >"$W/console/snap-imp.log" 2>&1 || true
  else
    docker exec -i -u kingbase "$IMP" bash -lc "ksql -h $SOCK -p $PORT -U system -d $db -v ON_ERROR_STOP=1 -f -" <<<"$q" >"$W/console/snap-imp.log" 2>&1 || true
  fi
  docker cp "$IMP:/tmp/snap/." "$dest/" 2>/dev/null
}

# ---------- 1. 源库 ----------
start_src || { echo "$CASE,$FAMILY,$MODE,$BK,$TDE,FAIL,source cluster 启动失败(见 console)" >> "$RESULTS"; cleanup; trap - EXIT; echo "RESULT $CASE FAIL"; exit 1; }
say "源集群就绪"

DBNAME=regress
FIX=$ROOT/fixture/base_pg.sql
[ "$FAMILY" = kb ] && [ "$MODE" != postgres ] && FIX=$ROOT/fixture/base_kb.sql
load_fixture $DBNAME "$FIX" || fail "fixture 装载失败(见 console/load.log)"
if [ "$TDE" = "1" ]; then
  sql_exec $DBNAME < "$ROOT/fixture/tde.sql" >"$W/console/load-tde.log" 2>&1 || fail "TDE fixture 装载失败"
fi
# 大对象（PG；金仓尽力而为）
sql_exec $DBNAME <<'EOF' >"$W/console/load-lo.log" 2>&1 || true
SELECT lo_from_bytea(0, decode(repeat('deadbeef', 1000), 'hex'));
SELECT lo_from_bytea(0, '\x0102030405'::bytea);
EOF

# 导出前 CHECKPOINT 并取 oid
if [ "$FAMILY" = pg ]; then
  sql_exec $DBNAME <<<"CHECKPOINT;" >/dev/null 2>&1 || true
  DBOID=$(docker exec "$C" psql -U postgres -d postgres -tAc "select oid from pg_database where datname='$DBNAME'")
else
  sql_exec $DBNAME <<<"CHECKPOINT;" >/dev/null 2>&1 || true
  DBOID=$(docker exec -u kingbase "$C" bash -lc "ksql -h $SOCK -p $PORT -U system -d test -Atc \"select oid from pg_database where datname='$DBNAME'\"")
fi
[ -n "$DBOID" ] || fail "取 db oid 失败"
say "dboid=$DBOID"

snap_src "$W/snap" src "$DBNAME"
CHECKS+=("snap_src")

# ---------- 2. 停机并复制数据目录 ----------
mkdir -p "$W/data"
if [ "$FAMILY" = pg ]; then
  docker stop "$C" >/dev/null 2>&1
  docker cp "$C:$PGDATA_IN/." "$W/data/" 2>"$W/console/datacp.err" || fail "docker cp PGDATA"
else
  docker exec -u kingbase "$C" bash -lc "sys_ctl -D /work/data -m fast stop" >/dev/null 2>&1 || fail "sys_ctl stop"
  sleep 1
  # 数据已在 /work/data（bind mount）；金仓版本标记为 SYS_VERSION
  [ -f "$W/data/PG_VERSION" ] || [ -f "$W/data/SYS_VERSION" ] && CHECKS+=("datadir") || fail "数据目录缺失"
fi
[ -d "$W/data/base/$DBOID" ] || fail "base/$DBOID 不存在（PGDATA 定位错误？）"

# ---------- 3. 宿主导出 ----------
say "导出（$BIN）"
"$BIN" --datadir "$W/data" --db-oid "$DBOID" --schema r --sql --ddl --full-schema --clog \
  --checksum md5 --import-script auto --report-file "$W/out/report.json" \
  -o "$W/out" --parallel 2 --jobs 2 >"$W/console/export.log" 2>&1
RC=$?; [ $RC -eq 0 ] && CHECKS+=("export rc=0") || fail "主导出 rc=$RC"
[ -f "$W/out/report.json" ] && CHECKS+=("report") || fail "缺 report.json"

# 大对象独立导出（-o 必须是已存在目录；产物固定名 large_objects.sql）
"$BIN" --datadir "$W/data" --db-oid "$DBOID" --large-objects -o "$W/out" >"$W/console/export-lo.log" 2>&1
RC=$?; [ $RC -eq 0 ] && CHECKS+=("lo rc=0") || say "WARN: 大对象导出 rc=$RC（金仓可缺 lo 支持）"
[ -s "$W/out/large_objects.sql" ] && CHECKS+=("lo file") || say "WARN: 无 large_objects.sql（可能无 LO 或金仓不支持）"

# --count 对照（取 report 无表时兜底）
"$BIN" --datadir "$W/data" --db-oid "$DBOID" --table-name r.t_basic --count >"$W/console/count.log" 2>&1
RC=$?; [ $RC -eq 0 ] && CHECKS+=("count rc=0") || fail "count rc=$RC"

# 串并行一致性：--parallel 1 再导一份 INSERT
"$BIN" --datadir "$W/data" --db-oid "$DBOID" --schema r --sql -o "$W/out2" --parallel 1 >"$W/console/export-p1.log" 2>&1 \
  || fail "串行导出失败"
if [ -d "$W/out2" ]; then
  ok=1
  for f in "$W"/out2/r.*.sql; do
    b=$(basename "$f")
    grep '^INSERT' "$f" | sort > "$W/console/a.lst"
    grep '^INSERT' "$W/out/$b" 2>/dev/null | sort > "$W/console/b.lst"
    diff -q "$W/console/a.lst" "$W/console/b.lst" >/dev/null || { ok=0; fail "并行/串行 INSERT 不一致: $b"; }
  done
  [ $ok -eq 1 ] && CHECKS+=("serial==parallel")
fi

# 分区父表不得有空壳数据文件；叶子必须存在
if [ "$FAMILY" = pg ]; then
  [ -e "$W/out/r.t_part.sql" ] && fail "分区父表出现空壳数据文件 r.t_part.sql" || CHECKS+=("no parent shell")
  [ -s "$W/out/r.t_part_p1.sql" ] && [ -s "$W/out/r.t_part_p2.sql" ] && CHECKS+=("partition leaves") || fail "分区叶子数据文件缺失"
fi

# TDE 专项：免费版必须拒绝；TDE 版 count 必须正确
if [ "$TDE" = "1" ]; then
  "$FREE" --datadir "$W/data" --db-oid "$DBOID" --schema r --sql -o "$W/out_free" >"$W/console/free.log" 2>&1
  RC=$?
  if [ $RC -ne 0 ] && grep -q "TDE\|密文\|解密" "$W/console/free.log"; then CHECKS+=("free rejects cipher"); else fail "免费版未拒绝密文 (rc=$RC)"; fi
  "$BIN" --datadir "$W/data" --db-oid "$DBOID" --table-name r.t_enc --count >"$W/console/count-enc.log" 2>&1
  grep -qE '(^|[^0-9])3([^0-9]|$)' "$W/console/count-enc.log" && CHECKS+=("tde count=3") || fail "TDE count != 3"
fi

# ---------- 4. 导入集群回灌 ----------
if [ "$FAMILY" = pg ]; then
  docker run -d --name "$IMP" -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_PASSWORD=x "$IMAGE" >/dev/null 2>&1 || fail "导入集群启动失败"
  for i in $(seq 1 60); do docker exec "$IMP" pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done
  docker exec "$IMP" psql -U postgres -d postgres -qc "create database regress" >/dev/null 2>&1 || fail "建导入库失败"
  docker cp "$W/out" "$IMP:/tmp/imp" >/dev/null 2>&1 || fail "docker cp 导出物失败"
  # schema 是否自带 CREATE SCHEMA
  if ! grep -rqi 'create schema' "$W/out"/*.ddl 2>/dev/null; then
    docker exec "$IMP" psql -U postgres -d regress -qc 'create schema r' >/dev/null 2>&1
  fi
  docker exec -e PSQL=psql -e PGUSER=postgres -e DB=regress "$IMP" sh /tmp/imp/import_all.sh >"$W/console/import.log" 2>&1
  RC=$?; [ $RC -eq 0 ] && CHECKS+=("import_all rc=0") || fail "import_all rc=$RC"
  [ -s "$W/out/large_objects.sql" ] && { docker exec "$IMP" psql -v ON_ERROR_STOP=1 -U postgres -d regress -f /tmp/imp/large_objects.sql >>"$W/console/import.log" 2>&1 || fail "LO 回灌失败"; }
else
  docker run -d --name "$IMP" -v "$W:/work" --entrypoint /bin/bash "$IMAGE" -c 'sleep infinity' >/dev/null 2>&1 || fail "导入集群启动失败"
  docker exec -u kingbase "$IMP" bash -lc "initdb -D /work/data2 -U system -A trust -E UTF8 --no-locale -m $KMODE --block-size=$BK" >"$W/console/initdb-imp.log" 2>&1 || fail "导入 initdb 失败"
  docker exec -u kingbase "$IMP" bash -lc "sys_ctl -D /work/data2 -l /work/console/server-imp.log -o '-p $PORT -c unix_socket_directories=$SOCK' start" >/dev/null 2>&1 || fail "导入 sys_ctl start 失败"
  for i in $(seq 1 60); do docker exec -u kingbase "$IMP" bash -lc "ksql -h $SOCK -p $PORT -U system -d test -Atc 'select 1'" >/dev/null 2>&1 && break; sleep 1; done
  docker exec -u kingbase "$IMP" bash -lc "ksql -h $SOCK -p $PORT -U system -d test -c 'create database regress'" >/dev/null 2>&1 || fail "建导入库失败"
  if ! grep -rqi 'create schema' "$W/out"/*.ddl 2>/dev/null; then
    docker exec -u kingbase "$IMP" bash -lc "ksql -h $SOCK -p $PORT -U system -d regress -c 'create schema r'" >/dev/null 2>&1
  fi
  printf '#!/bin/sh\nexec ksql -h /tmp -p 54321 -U system "$@"\n' > "$W/psqlw" && chmod 755 "$W/psqlw"
  docker exec -u kingbase -e PSQL=/work/psqlw -e DB=regress -e MAINTDB=test "$IMP" bash -lc 'cd /work && sh /work/out/import_all.sh' >"$W/console/import.log" 2>&1
  RC=$?; [ $RC -eq 0 ] && CHECKS+=("import_all rc=0") || fail "import_all rc=$RC"
  if [ -s "$W/out/large_objects.sql" ]; then
    docker exec -u kingbase "$IMP" bash -lc "ksql -h $SOCK -p $PORT -U system -d regress -v ON_ERROR_STOP=1 -f /work/out/large_objects.sql" >>"$W/console/import.log" 2>&1 || say "WARN: LO 回灌失败（金仓可能不支持）"
  fi
fi

# ---------- 5. 导入侧快照对比 ----------
snap_imp "$W/snap_imp"
ok=1
for f in "$W"/snap/*.csv "$W"/snap/*.cnt; do
  b=$(basename "$f")
  cmp -s "$f" "$W/snap_imp/$b" || { ok=0; fail "快照不一致: $b"; }
done
[ $ok -eq 1 ] && CHECKS+=("snap roundtrip")

# count 数值对照
CN=$(tr -d '[:space:]' < "$W/snap/t_basic.cnt" 2>/dev/null)
if grep -qE "(^|[^0-9])${CN}([^0-9]|$)" "$W/console/count.log" 2>/dev/null; then CHECKS+=("count=$CN"); else fail "count 输出不含 $CN"; fi

# ---------- 结果 ----------
say "checks: ${CHECKS[*]}"
if [ ${#FAILS[@]} -eq 0 ]; then
  STATUS=PASS; NOTE="checks=$(IFS=';'; echo "${CHECKS[*]}")"
else
  STATUS=FAIL; NOTE="$(IFS=';'; echo "${FAILS[*]}")"
fi
echo "$CASE,$FAMILY,$MODE,$BK,$TDE,$STATUS,$NOTE" >> "$RESULTS"
echo "RESULT $CASE $STATUS"
