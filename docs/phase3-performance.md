# Phase 3: performance

Measured on 2026-12-21. "Old" is the version before this phase.

## 10,000 VMs on the synthetic server

`cmd/fakeops` with 10,000 VMs, 500 hosts and 50 clusters, samples every 5 minutes. It answers
as slowly as the lab would (see below) and serves 8 calls at a time. p50 / p95 over 2 to 10 runs, so
p95 is the slowest run. That is usually the first, which also has to list the resources.

| Query | Old | Ops calls | New | Ops calls |
|---|---|---|---|---|
| Hosts, CPU now | 303 / 540 ms | 1 | 303 / 550 ms | 1 |
| All VMs, top 10 CPU now | 1,177 / 5,271 ms | 10 | 1,185 / 2,519 ms | 10 |
| All VMs, count per cluster now | 1,414 / 1,422 ms | 11 | 1,182 / 1,432 ms | 10 |
| One cluster, VM CPU, 1h | 172 / 289 ms | 2 | 158 / 293 ms | 1 |
| Hosts, CPU, 1h | 345 / 350 ms | 1 | 347 / 391 ms | 1 |
| All VMs, CPU by cluster, 1h | 1,494 / 1,505 ms | 11 | 1,255 / 1,278 ms | 10 |
| All VMs, top 10 memory, 1h | 1,267 / 1,276 ms | 10 | 1,249 / 1,267 ms | 10 |
| All VMs, disks by instance, 1h | 1,451 / 1,469 ms | 10 | 1,434 / 1,455 ms | 10 |
| Hosts, hourly average, 24h | 709 / 934 ms | 1 | 208 / 440 ms | 1 |
| All VMs, 30m average by cluster, 24h | 7,155 / 7,155 ms | 11 | 915 / 2,249 ms | 10 |
| All VMs, hourly average, 7d | 12,127 / 12,127 ms | 11 | 1,882 / 1,907 ms | 10 |
| All VMs, hourly maximum, 7d | 11,923 / 11,923 ms | 10 | 1,861 / 1,863 ms | 10 |
| One cluster, plain 7d | 1,183 / 1,290 ms | 2 | 739 / 839 ms | 2 |

Calls are for a repeated query. The 7-day average without rollups takes 11.6 s in the new version:
82 smaller calls instead of 10, about as fast as before. Most of that time is Ops. opsql needs
less than 0.3 s for 2 million samples.

| Eight panels up to 1h at once | Old | New |
|---|---|---|
| first load | 8.4 s, 59 calls | 5.6 s, 67 calls |
| later loads | 4.3 s, 56 calls | 4.2 s, 53 calls |

**Targets.** 7 days across all VMs in under 15 s: met, 1.9 s with rollups and 11.6 s without. 1h
queries with p95 under 3 s: met one at a time, **missed for a whole dashboard**, where five of the
eight panels read all 10,000 VMs. Those 50 calls take Ops about 4 s at 8 at a time. More
parallel calls did not help the lab.

## The lab

Both versions at once, with their queries alternating, 19 rounds. The lab's own speed varies a lot,
so p95 says little. All range queries gave the same results in every round.

| Query | Old p50 | New p50 |
|---|---|---|
| Hosts, CPU now | 79 ms | 87 ms |
| All VMs, top 10 CPU now | 97 ms | 107 ms |
| All VMs, count per cluster now | 150 ms | 107 ms |
| One cluster, VM CPU, 1h | 117 ms | 94 ms |
| Hosts, CPU, 1h | 89 ms | 91 ms |
| All VMs, CPU by cluster, 1h | 133 ms | 102 ms |
| All VMs, top 10 memory, 1h | 112 ms | 90 ms |
| All VMs, disks by instance, 1h | 126 ms | 134 ms |
| Hosts, hourly average, 24h | 84 ms | 52 ms |
| All VMs, 30m average by cluster, 24h | 176 ms | 73 ms |
| All VMs, hourly average, 7d | 287 ms | 69 ms |
| All VMs, hourly maximum, 7d | 299 ms | 79 ms |
| One cluster, plain 7d | 342 ms | 332 ms |

## How fast Ops answers

Lab, one stat key, four calls each:

| Call | Time |
|---|---|
| stats, 1,000 ids, 10 minutes raw | 560–630 ms |
| stats, 1,000 ids, 1 hour raw | 530–660 ms |
| stats, 1,000 ids, 24 hours raw | 1.1–1.4 s |
| stats, 1,000 ids, 24 hours in hourly buckets | 240–290 ms |
| latest stats, 1,000 ids | 570–690 ms |
| 2,729 resources, one page | 1.1–1.5 s |
| 2,729 resources, pages of 1,000 in parallel | 760–790 ms |
| one property of 2,729 resources | 50 ms, first time 255 ms |
| 16 calls, 1 / 2 / 4 / 8 / 16 at a time | 5.4 / 3.2 / 2.4 / 1.3 / 1.5 s |

- **Latest values are not faster** than the raw samples of the last 10 minutes, so `--latest` is off.
- **500 or 1,000 resources per call** take equally long in total. 1,000 needs half the calls.

## Rollups

`MINUTES` buckets start exactly at `begin` if that is a whole minute, also for the first bucket.
All 40 combinations of AVG, MIN, MAX, SUM and COUNT with buckets of 15 minutes to 1 day and various
offsets matched the raw samples of the VMs. `HOURS` buckets follow the clock and are not used.

`TestLiveRollups` compares 25 queries with and without rollups for three selectors in the lab. All
points were equal.

## Not measured

- A real installation with thousands of VMs. The synthetic server assumes that Ops slows down in
  proportion to the number of resources and samples.
- Several users at the same time.
