# Phase 0 findings: how the Ops API behaves

Tested on 2026-12-21 against VCF Operations 9.1.2.0 (build 25946717), a lab with 2,828
resources, 62 of them VMs. 37 VMs are in state `STARTED`, 25 are `NOT_EXISTING` (deleted).

"Matches" below means that the returned set of resource ids was identical to a set computed
client side from each VM's name, health and `/properties`. To repeat the tests:
`probe run query`, `probe run data` and `probe run edge`. Sample responses are in
`testdata/fixtures/`.

## Summary for the matcher compiler

1. Property conditions on strings support only `EQ`, `NOT_EQ`, `CONTAINS`, `NOT_CONTAINS`,
   `EXISTS` and `NOT_EXISTS`. There is no regex on properties.
2. String comparison ignores case. `EQ` and `CONTAINS` therefore return a superset, which is
   safe to filter afterwards. `NOT_EQ` and `NOT_CONTAINS` can drop correct results.
3. A query has one property group and one stat group, each all-AND or all-OR. Groups and
   top-level fields are ANDed. There is no nesting.
4. Any property, stat or health filter silently hides resources that are not `STARTED`.
5. `name` and `regex` take arrays but use only the first element. If both are set, `regex`
   is ignored.
6. The Java regex on names supports lookahead, so every name matcher fits in one `regex`.

Always run the original PromQL matchers client side on what comes back. Ops filters only
narrow the candidates.

| PromQL matcher | Send to Ops | Exact? |
|---|---|---|
| `name="v"` | `regex: ["\Qv\E"]` (not `name`, which is a substring match) | yes |
| `name=~"re"` | `regex: ["re"]` | yes, for syntax RE2 and Java share |
| `name!="v"`, `name!~"re"` | `regex: ["(?!(?:re)$).*"]` | yes |
| several name matchers | one regex: `(?=(?:a)$)(?!(?:b)$).*` | yes |
| `resource_kind="K"`, `=~"A\|B"` | `resourceKind: ["A","B"]` | superset, ignores case |
| `resource_kind!=`, `!~` | expand client side from the known kinds | yes |
| `health="RED"`, `=~"RED\|ORANGE"` | `resourceHealth: [...]`, upper case only | yes, `STARTED` only |
| `health!=`, `!~` | send the remaining health values | yes, `STARTED` only |
| `prop="v"` | `EQ` | superset, ignores case |
| `prop="2"` where the property may be numeric | `EQ stringValue "2"` OR `EQ doubleValue 2` | superset |
| `prop=~"a\|b"` (literals only) | OR of `EQ` | superset |
| `prop=~".*lit.*"` or a regex with a required literal | `CONTAINS lit` | superset, string properties only |
| `prop=~"re"`, other, not matching empty | `EXISTS` | superset |
| `prop!="v"`, `prop!~"re"` | nothing, filter client side | - |
| `prop=""` | `EQ ""` OR `NOT_EXISTS` | yes |
| `prop!=""` | `EXISTS` AND `NOT_EQ ""` | yes, string properties |

A matcher that needs OR can share a query with other property matchers only by running
several queries and intersecting ids, or by sending one matcher and filtering the rest
client side. Start with the second: it is one round trip.

## a. Version and authentication

- Version: `VCF Operations 9.1.2.0`. Even `/api/versions/current` needs a token (401 without).
- Auth sources: one `VIDB` (VCF SSO) and one `ACTIVE_DIRECTORY`. Not saved as a fixture,
  because the response has directory host and account names in it.
- HTTP Basic: **401** on `/api/versions/current` and `/api/resources`, sent with the same
  user name and password that had just been accepted by `token/acquire`.
- Tokens last 6 hours.

**Consequence:** the service must exchange user name and password for a token itself and cache
it per user. A Basic header cannot simply be forwarded. Not determined: whether a server
setting can turn Basic on.

## b. How filters combine

A = powered off (13), B = numCpu > 4 (8), S = cpu > 5 (13), T = mem > 30 (17).

| Query | Count | Matches |
|---|---|---|
| property A OR B | 17 | union |
| property A AND B | 4 | intersection |
| stat S OR T | 18 | union |
| stat S AND T | 12 | intersection |
| property OR + stat AND | 4 | (A∪B) ∩ (S∩T) |
| property OR + stat OR | 4 | (A∪B) ∩ (S∪T) |
| property AND + stat AND, or + stat OR | 0 | groups ANDed |
| health GREEN + property OR | 14 | ANDed |
| `name` + property OR | 10 | ANDed |
| `regex` + health | 13 | ANDed |
| `name` + `regex` | 1 | `regex` ignored |
| array of groups, nested group | - | HTTP 400 |

Stat conditions also drop resources that lack the stat: `cpu|usage_average >= 0` returned 26 of the
37 started VMs.

**Consequence:** an AND of ORs works only when one OR is on properties and the other on stats
or a top-level field.

## c. Negative operators and missing properties

Checked on five string properties. For `config|policy_name` (of 37 started VMs, 30 have it):

| Condition | Count | Matches |
|---|---|---|
| `EQ v` | 23 | equal |
| `NOT_EQ v` | 14 | missing included |
| `NOT_CONTAINS v` | 14 | missing included |
| `EXISTS` / `NOT_EXISTS` | 30 / 7 | has it / lacks it |
| `EQ ""` | 0 | only stored empty strings, not missing |
| `NOT_EQ ""` | 37 | missing included |
| `EQ ""` OR `NOT_EXISTS` | 7 | PromQL `=""` |
| `EXISTS` AND `NOT_EQ ""` | 30 | PromQL `!=""` |

- Including missing ones is also what PromQL does for `!=`, but the comparison ignores case:
  `NOT_EQ "POWERED ON"` removed the VMs with `Powered On`. PromQL would keep them.
- An unknown property key gives no error: `EQ` returns nothing, `NOT_EQ` all started VMs.
- Many properties hold the text `none` instead of being absent, e.g. `summary|guest|ipAddress`.
  Such a value is not empty to PromQL.

**Deleted resources.** `NOT_EXISTING` VMs come back from queries on kind, name or regex, but
never once a property, stat or health condition is added, not even `NOT_EQ`. Their
`/properties` still return old values. So adding a matcher can change which universe is
searched.

For deleted VMs `stats/query` still returns history, but `properties/latest/query` returns
nothing, so bulk property matching cannot work on them.

**Consequence:** always send `resourceState` explicitly. Default to `["STARTED"]`. Offer
deleted resources as an opt-in, with all property matchers filtered client side.

## d. Names

| Field | Behaviour | Evidence |
|---|---|---|
| `name` | substring, ignores case, no wildcards | `vc-0` → 2, `VC-01` → 1, `vc-*` → 0 |
| `regex` | full match, case sensitive | `vc` → 0, `vc-.*` → 2, `VC-.*` → 0 |

`(?i)`, `\d`, `|`, `[..]`, anchors, `\Q..\E` and lookahead all work. An invalid regex gives
HTTP 500, so validate it with Go's RE2 first.

Names are not unique: two different VMs are both called `t-ubuntu-24`.

**Consequence:** every series needs a resource id label. Otherwise PromQL fails on duplicate
label sets.

## e. Operators

The server lists 21 operators (`IN`, `LIKE`, `REGEX`, `STARTS_WITH`, `EMPTY`, ...) but its own
validation rejects most of them with HTTP 400:

| Value given | Accepted |
|---|---|
| `stringValue` | `EQ`, `NOT_EQ`, `CONTAINS`, `NOT_CONTAINS` |
| `doubleValue` | `EQ`, `NOT_EQ`, `LT`, `GT`, `LT_EQ`, `GT_EQ` |
| none | `EXISTS`, `NOT_EXISTS` |

- `IN` and `NOT_IN` are refused whatever the value, so there is no multi-value format to find.
  Use OR of `EQ`. 1,000 conditions in one query took about 0.1 s and the last one was honoured.
- `CONTAINS` has no wildcards: `%`, `_`, `*`, `?` and `.*` are literal.
- Types matter. On numeric properties a string `EQ` never matches ("2", "2.0"), and a string
  `NOT_EQ` returns only resources that lack the property.

**Consequence:** numeric properties need `doubleValue`. Where the type is unknown, send both
forms with OR (verified: 18 of 18 for numCpu = 2).

## f. Arrays

| Field | Several values |
|---|---|
| `resourceKind` | OR (62 + 5 + 2 = 69), ignores case |
| `resourceHealth` | OR, case sensitive, unknown value → 400 |
| `resourceId` | OR, ANDed with conditions |
| `name`, `regex` | **only the first element is used**, no error |

`resourceHealth: ["GREY"]` returned nothing although the 25 deleted VMs show GREY. That fits
the `STARTED`-only rule in section c. An unknown kind returns an empty list.

## g. Stats

- **Shape:** `values[].resourceId`, `values[].stat-list.stat[]` with parallel `timestamps` and
  `data` arrays. Resources or keys without data are left out, with no error.
- **Instances:** the instance is part of the key, e.g. `virtualDisk:scsi0:0|actualUsage`. Asking
  for `virtualDisk|actualUsage` returns every instance (15 on one VM). `virtualDisk:*|...`
  returns nothing. Instance names contain `:`, so split at the first one. There is also an
  instance called `Aggregate of all instances`.
- **Raw timestamps:** not aligned to round times. All powered-on VMs shared the latest
  timestamp. Samples are about 301 s apart, with a shortest gap of 259 s. This lab had one
  72-minute hole.
- **Buckets** (`AVG`, `MAX`, `SUM`, `COUNT`, `LATEST` tested): the timestamp is the bucket's
  **last millisecond** (`13:59:59.999`).
  - `HOURS` and `DAYS` align to the clock, and `MINUTES` to `begin` rounded down to the minute.
    `60 MINUTES` is not `1 HOURS`.
  - The first bucket includes samples from **before** `begin`. The last can be stamped in the
    **future** and covers only the data so far.
- `rollUpType: NONE` without an interval gives 400. For raw data, leave out all roll-up fields.
- **Limit: 1,000 resource ids** per call (1,001 → 422).

| Ids, 1 h raw, one key | Time |
|---|---|
| 50 | 113 ms |
| 200 | 109 ms |
| 500 | 243 ms |
| 1,000 | 756 ms |

24 VMs × 4 keys × 7 days: 172,244 points, 5.5 MB, 0.65 s.

**Consequence:** the default PromQL lookback of 5 minutes is shorter than the sample spacing,
so graphs would have holes. Use at least 10 minutes. Use whole buckets only: align `begin` and
drop a bucket whose timestamp is after now. Batch 500 ids per call.

## h. Latest values

- **Stats:** same shape as above, limit 1,000 ids (more → 400), 0.5 s for 1,000. Returns stale
  values: powered-off VMs came back with samples from November. `currentOnly: true` cut 8
  results to 2, whose samples were still 17 hours old, so check the timestamp as well.
- **Properties:** `property-contents.property-content[]`, with strings in `values` and numbers in
  `data`. That tells the two types apart. 2,729 ids in one call took 0.1 s and no limit was hit.
  Unlike stats, a property key without its instance returns nothing.

**Consequence:** fetching the properties for client-side filtering is cheap, so weak pushdown
costs little at this size.

## i. Relationships

`DESCENDANT` from a cluster with a nested `resourceQuery` works. Paging is the usual `pageInfo`,
and `totalCount` counts the filtered result (58 VMs, 33 started, 24 powered on). Property, OR and
regex filters inside the nested query also worked. Results are in `resourcesRelations[]`, each
with the `resource` and the ids of its `relatedResources`.

It is not the same as filtering on `summary|parentCluster`: the four VM templates have that
property but are not descendants of the cluster.

## j. Paging

`pageInfo` has `totalCount`, `page` (from 0) and `pageSize`.

| `pageSize` | Result |
|---|---|
| missing or 0 | 1,000 |
| up to 10,000 | honoured |
| above 10,000 | cut to 10,000, shown in `pageInfo` |
| -1 | all 2,828 |

Six pages of 500 returned every resource exactly once. A page past the end is empty. Links in GET
responses are HTML-escaped (`&amp;`), so build page URLs yourself.

**Consequence:** use `pageSize=10000` and read the size back from `pageInfo`.

## k. Added in Phase 2: names, instances and states

- `GET /api/adapterkinds/{a}/resourcekinds/{r}/statkeys` lists the stat keys defined for a kind
  (952 for VirtualMachine): base keys without instances, many never collected, and some
  collected ones missing, e.g. `RingBuffer|eth0|pktsRxOk`.
- `POST /api/resources/stats/latest/query` without `statKey` returns every collected series of
  many resources, and is the cheapest way to list real keys (37 VMs: about 1 s to 4 s).
  `GET /api/resources/statkeys` takes only one resource.
- `GET /api/resources/properties` works for many resource ids. `properties/latest/query`
  without keys gives 400.
- Asking for a base stat key returns the plain series and all instances, also with instances on
  two levels (`diskspace:98|snapshot:snapshot-1|used`). A key with only some of its
  instances returns nothing.
- Text stats, e.g. `health|reports|hostd|state`, have `values` and no `data`.
- `data` can contain the text `"Infinity"` instead of a number.
- `resourceState: ["NONE"]` returns an empty list although `totalCount` counts all resources.
  Next to another state it gives 400. `["UNKNOWN"]` alone returns all resources in any state,
  but adds nothing next to other states.

## l. Added in Phase 4: relationships, tags and top-N

Relationships (`POST /api/resources/bulk/relationships`):

- The nested `resourceQuery` honours kind, state, health, regex, id, `resourceTag` and
  `propertyConditions`. The last two were compared by id with the plain resource query.
- Without a state it also returns deleted resources.
- `hierarchyDepth` is 1 to 10, and 10 by default. More gives 400.
- An unknown id gives 404 for the whole call, and an empty list of ids gives 400.
- 2,729 ids in one call took 1.2 s.
- Names are far from unique: 495 names are shared by several started resources.

Tags:

- `resourceTag` ignores case, takes a category without a name, and ANDs several entries.
- The property `summary|tagJson` has the tags as JSON, or the text `none`.

Top-N (`GET /api/resources/stats/topn`) is not used, because it is neither exact nor faster:

- It ranks by the average over the window. PromQL's `topk` ranks by the latest value. In 114
  windows of 10 minutes on the lab, the top 5 were the right VMs in 106 and in the right order
  in 75. Its order was that of the average in all 114.
- With one sample per resource both agree (18 of 18), but opsql cannot know that beforehand.
- For `topk` of an average it could be exact, but rollups are faster: 400 resources over 7
  days took about 480 ms with top-N and 130 ms with one rollup bucket.
- It returned nothing for a stat that only has instances.

## Not determined

- Whether HTTP Basic can be enabled on the server.
- `resourceTag` for resources with several tags. The lab has one tag, on one cluster.
- Resource states other than `STARTED` and `NOT_EXISTING`, e.g. stopped collection.
- Raw data retention. The oldest sample is from 2026-10-02, which looks like the lab's age.
- Which time zone `HOURS` and `DAYS` buckets use. They matched UTC here.
- Performance on a large installation. Everything above is from 2,828 resources.
