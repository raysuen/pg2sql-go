-- TDE 回归 fixture（仅金仓 + sysencrypt）：合成密钥，勿用于任何真实环境
create extension if not exists sysencrypt;

create table r.t_enc(
  id int primary key,
  tag varchar(40),
  payload text,
  amt numeric(12,2)
) ENCRYPTED BY 'synthetic-regress-key';

insert into r.t_enc values (1,'plain','hello',1.25);
insert into r.t_enc values (2,'toast', repeat('encrypted-toast-payload-', 5000), 99999999.99);
insert into r.t_enc values (3,'中文', '加密中文内容测试', null);

create index t_enc_tag_idx on r.t_enc(tag);

create table r.t_enc2(
  id bigint,
  v text
) ENCRYPTED BY 'synthetic-regress-key';
insert into r.t_enc2 values (1, 'x'), (2, repeat('y', 9000));

-- v1.4.6（十三审 R1）：update+vacuum 产生 LP_REDIRECT 行指针的页
-- （redirect 目标是 OffsetNumber，不是字节偏移；旧校验会把整页判坏）
create table r.t_enc_hot(
  id int primary key,
  v text
) ENCRYPTED BY 'synthetic-regress-key';
insert into r.t_enc_hot select g, 'val-'||g from generate_series(1, 50) g;
update r.t_enc_hot set v = v || '-upd';
vacuum r.t_enc_hot;

-- 对照：未加密表与加密表共存
create table r.t_plain(id int, v text);
insert into r.t_plain values (1,'plain-row');
