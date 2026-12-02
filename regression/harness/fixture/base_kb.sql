-- 金仓 ORA / MySQL 兼容模式 fixture — 仅使用保守类型
create schema r;

create table r.t_basic(
  id int primary key,
  vc varchar(120),
  tx text,
  nm numeric(18,4),
  bg bigint,
  dt date,
  ts timestamp
);
insert into r.t_basic values
 (1,'alpha','中文文本-测试-Ⅰ','12345.6789',9223372036854775807,'2020-02-29','2020-02-29 12:34:56'),
 (2,'',null,0,-1,'1999-12-31','1999-12-31 23:59:59'),
 (3,null,'line1
line2',-0.0001,null,'2000-01-01','2000-01-01 00:00:00');

create table r.t_null(id int, a int, b text);
insert into r.t_null values (1,null,null),(2,0,''),(3,null,'x');

create table r.t_toast(id int primary key, tag varchar(20), big1 text, big2 text);
insert into r.t_toast values (1,'compressible', repeat('The quick brown fox jumps over the lazy dog. ', 3000), repeat('abcdefghij', 20000));
insert into r.t_toast values (2,'repeat', repeat('0123456789abcdef', 8000), null);

create table r.t_empty(id int, v text);

create view r.v_basic as select id, vc from r.t_basic where id > 0;
