create table parts (
  id        bigint primary key,
  gadget_id bigint not null
);

---- create above / drop below ----

drop table parts;
