-- 普通回归 fixture（PostgreSQL / 金仓 PG 模式）— 全类型覆盖
create schema r;

create table r.t_basic(
  id int primary key,
  vc varchar(120),
  tx text,
  nm numeric(18,4),
  bg bigint,
  dt date,
  ts timestamp,
  byt bytea,
  js jsonb,
  arr int[]
);
insert into r.t_basic values
 (1,'alpha','中文文本-测试-Ⅰ','12345.6789',9223372036854775807,'2020-02-29','2020-02-29 12:34:56.789','\xdeadbeef','{"k":1,"s":"v"}','{1,2,3}'),
 (2,'',null,0,-1,'1999-12-31','1999-12-31 23:59:59','\x00','{}',null),
 (3,null,'line1
line2',-0.0001,null,'2000-01-01','2000-01-01 00:00:00',null,null,'{4,NULL,6}');

create table r.t_null(id int, a int, b text);
insert into r.t_null values (1,null,null),(2,0,''),(3,null,'x');

create table r.t_toast(id int primary key, tag varchar(20), big1 text, big2 text, big3 bytea);
insert into r.t_toast values (1,'compressible', repeat('The quick brown fox jumps over the lazy dog. ', 3000), repeat('abcdefghij', 20000), null);
insert into r.t_toast values (2,'binary', null, null, decode(repeat('00ff10a3',15000),'hex'));

create table r.t_part(id int, note varchar(50)) partition by range (id);
create table r.t_part_p1 partition of r.t_part for values from (0) to (100);
create table r.t_part_p2 partition of r.t_part for values from (100) to (200);
insert into r.t_part values (1,'a'),(50,'b'),(100,'c'),(199,'d');

create view r.v_basic as select id, vc from r.t_basic where id > 0;
