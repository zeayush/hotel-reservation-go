// Package cdccheck is the end-to-end check of IMPLEMENTATION_PLAN.md §8, run
// by make test-cdc against the compose stack (make up-deps, make up-cdc): a
// slot change made in Postgres reaches the Redis cache within 2s, through
// Debezium and the CDC consumer. It writes a throwaway hotel to the
// development database. The test needs the cdc build tag.
package cdccheck
