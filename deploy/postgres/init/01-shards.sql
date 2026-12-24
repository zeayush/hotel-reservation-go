-- Shard 1's database (IMPLEMENTATION_PLAN.md §9). Shard 0 is POSTGRES_DB
-- (hotel). Runs once, when the data volume is created: on an older volume,
-- run this by hand or `make down` and remove the volume.
CREATE DATABASE hotel_shard1 OWNER hotel;
