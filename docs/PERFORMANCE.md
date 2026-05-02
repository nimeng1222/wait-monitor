# Performance and Scalability Notes

Last updated: 2026-05-01

This document keeps stage 8 intentionally evidence-driven. The project should not add Redis, PostgreSQL, or APM infrastructure only because it looks more "enterprise". Add new infrastructure only after local measurements show a specific bottleneck and the operational cost is justified.

## Current Stance

- SQLite remains the default and is expected to be enough for small and medium single-node deployments.
- Record ingestion currently keeps recent reports in memory and compacts older metric records into long-term tables.
- The first scalability questions to answer are record write throughput, compaction cost, query latency on long-term records, and operational visibility.

## Benchmarks

Run record-path benchmarks from `wait-main`:

```bash
go test -run '^$' -bench '^Benchmark(RecordInsert|FlushRecordCompaction|MigrateOldRecords)' -benchmem ./database/records
```

For a faster smoke check while iterating:

```bash
go test -run '^$' -bench '^BenchmarkMigrateOldRecordsSQLite$' -benchmem -benchtime=100ms ./database/records
```

The benchmark file is `database/records/records_benchmark_test.go`.

Benchmarks cover:

- One-by-one SQLite record inserts.
- Batched SQLite record inserts with batch size 256.
- Long-term record upsert batches using the production compaction batch size.
- Old-record compaction over multiple clients and 12 hours of minute-level samples.

## Local Baseline

Latest local smoke run:

```text
Date: 2026-05-01
Host: macOS / darwin arm64 / Apple M4
Command: go test -run '^$' -bench '^Benchmark(RecordInsert|FlushRecordCompaction|MigrateOldRecords)' -benchmem -benchtime=100ms ./database/records

BenchmarkRecordInsertOneByOneSQLite-10            15.659 us/op     10.5 KB/op      108 allocs/op
BenchmarkRecordInsertInBatchesSQLite-10          767.289 us/op    802.2 KB/op     7236 allocs/op   # 256 records/op
BenchmarkFlushRecordCompactionBatchSQLite-10     805.609 us/op    806.6 KB/op     7293 allocs/op   # 256 records/op
BenchmarkMigrateOldRecordsSQLite-10               44.705 ms/op     34.2 MB/op   509783 allocs/op   # 7200 input records
```

Interpretation:

- Batched writes are roughly 5x cheaper per record than one-by-one inserts in this local smoke run.
- Compaction over 10 clients x 12 hours of minute samples completed well under 100 ms on the test machine.
- These numbers do not justify adding PostgreSQL or Redis by themselves; they point first toward preserving batch writes, measuring production hardware, and keeping compaction observable.

## Decision Rules

Use these as rough thresholds before changing infrastructure:

- If compaction regularly blocks normal API work, first tune batch size and scheduling before changing databases.
- If SQLite write latency is dominated by one-by-one inserts, prefer batching and transaction tuning before PostgreSQL.
- If long-term queries are slow, inspect indexes and query shape before adding cache.
- If dashboards become expensive because many users poll the same data, consider a small in-process cache before Redis.
- If production debugging lacks visibility, add low-cardinality metrics before full APM.

## Suggested Next Measurements

1. Run the record benchmarks on the deployment class hardware, not only on a developer laptop.
2. Capture the number of nodes, report interval, and retention settings with every result.
3. Add a query benchmark for `GetRecordsByClientAndTime` after the test harness can safely inject a test DB into `dbcore`.
4. Add a production-safe debug endpoint or structured logs for compaction duration, deleted rows, and long-term rows written.
5. Revisit PostgreSQL only if SQLite write/query measurements become the limiting factor under realistic load.

## What Not To Do Yet

- Do not introduce Redis before proving repeated cross-request recomputation is the bottleneck.
- Do not switch to PostgreSQL only for future-proofing.
- Do not add high-cardinality metrics labels such as raw UUIDs or IP addresses.
- Do not make compaction more frequent without measuring database write pressure.
