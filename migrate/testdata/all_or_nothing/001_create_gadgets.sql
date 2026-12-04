-- Irreversible (no separator): a down walk through it is refused. Under the single-transaction
-- mode the refusal comes before anything runs, even though 002 would be reversed first.
create table gadgets (id bigint primary key);
insert into gadgets (id) values (1);
