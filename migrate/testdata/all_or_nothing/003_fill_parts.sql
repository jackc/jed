-- The first statement succeeds; the second fails (42P01: there is no table "nope"). The per-step
-- walk is left at version 2; the single-transaction walk at the version it started from.
insert into parts (id, gadget_id) values (1, 1);
insert into nope (id) values (1);

---- create above / drop below ----

delete from parts;
