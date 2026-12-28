# billingsim: run billing on a copy of the data, against fakes

Runs the real `orders billing …` commands, without `--dry-run`, on a **local copy**
of the orders DB, with every external service replaced by a local fake. Two
versions of orders run on two identical copies, and the copies are compared
order by order. It answers "what does this change do to a real billing run?"
for changes that `--dry-run` cannot show: `--dry-run` fakes the gateway call
itself, so the code that reads external_payments' answer never runs.

Used for #77 (charge routes, 403), #85 (unknown charge outcome) and #100
(pay at course end). The PR descriptions have the results.

> **Nothing here may reach production.** The external_payments URL is a
> constant in `pkg/pelecard/types.go`, not configuration: a binary built from
> the tree as is charges real cards. Run only binaries made by `build.sh`, only
> through `run.sh`, only on a local database.

## Guards

| What | Where |
|---|---|
| The checkout host is rewritten to the fake before the build; a binary that still names a `kbb1.com` or `pelecard.biz` host is deleted. Versions before #13 called Pelecard directly, so they cannot be built. | `build.sh` |
| `run.sh` refuses such a binary too, whoever built it. | `run.sh` |
| The DB host is always `localhost`; only the database name is a parameter. | `run.sh` |
| The fake listens on loopback only; if it does not start, orders is not run. | `fakeext`, `run.sh` |
| orders runs under `env -i` in an empty directory: no `.env`, no `DB_*`/`NATS_URL` from your shell. `SENTRY_DSN` is empty. Without NATS, events are only logged. | `run.sh` |
| `seed` and `compare` refuse any database URL that is not on this machine. | `localdb` |

## The fake (`fakeext`)

One server for external_payments, Keycloak, profile, accounting and Priority.
Profile answers 404 (pricing falls back to the account email), accounting and
Priority report no donations, muhlafim reports no card changes.

Every charge gets a case fixed by its order id (a hash), so every version gets
the same answer for the same order:

| Case | Share | Token charge answer | EMV answer | Later, `GET /vh/charge` says |
|---|---|---|---|---|
| success | 60% | `{"status":"success"}` | success | cancel |
| decline | 20% | `{"status":"declined"}` | declined | cancel |
| http400 | 4% | 400 JSON | success | cancel |
| pending | 3.8% | `{"status":"pending"}` | success | valid |
| http502 | 4% | 502 HTML | success | invalid |
| badbody | 4% | 200, not JSON | success | in-process |
| drop | 4% | connection closed | success | JSON 404 (no such request) |
| timeout | 0.2% | no answer | success | valid |

An EMV charge after an unknown outcome succeeds on purpose: a version that
falls back shows up as a second charge. `-forbidden` answers every charge 403.
Every call goes to `<run>.calls.jsonl`; a path the fake does not know is
logged as `unhandled` and `compare` lists it.

## Running a comparison

You need Docker, Go and a dump of the orders DB.

```sh
# 1. A local Postgres with the dump restored as "base" (plain SQL dump; owner
#    lines refer to a production role, so drop them).
docker run -d --name ordersdb-copy -e POSTGRES_PASSWORD=pg -p 127.0.0.1:55442:5432 postgres:18
docker exec ordersdb-copy createdb -U postgres base
xz -dc dump.sql.xz | grep -v 'OWNER TO' | docker exec -i ordersdb-copy psql -U postgres -q -d base

# 2. Optional, for scheduled charges (#100): seed registrations once, into base.
go run ./tools/billingsim/seed -db postgres://postgres:pg@localhost:55442/base -n 400 -charge-in 2m

# 3. One identical copy per version.
docker exec ordersdb-copy createdb -U postgres -T base before
docker exec ordersdb-copy createdb -U postgres -T base after

# 4. Build both versions, pointed at the fake.
tools/billingsim/build.sh origin/master~1 sim-out/orders-before
tools/billingsim/build.sh origin/master   sim-out/orders-after

# 5. Run the same command on each.
tools/billingsim/run.sh sim-out/orders-before before before -- billing start --month 12 --year 2026
tools/billingsim/run.sh sim-out/orders-after  after  after  -- billing start --month 12 --year 2026

# 6. Compare.
go run ./tools/billingsim/compare \
  -a postgres://postgres:pg@localhost:55442/before -b postgres://postgres:pg@localhost:55442/after \
  -calls-a sim-out/before.calls.jsonl -calls-b sim-out/after.calls.jsonl
```

`compare` prints how many orders ended the same, then each kind of change
with a count and an example order, e.g.

```
125412 orders in both: 124811 the same, 601 differ
     601  paid renewed [failed/t,success/e]  ->  paid charge_pending [pending/t]   e.g. order 1234
```

(status, flag, then the payments: status/terminal, `t` token, `e` EMV).

More runs on the same copies continue from where they left off:
`-- billing reconcile-pending --older-than 1s`, `-- billing charge-scheduled`,
`-forbidden -- billing start …` (on fresh copies).

A run takes a few minutes on a production-sized copy. Clean up with
`docker rm -f ordersdb-copy` and `rm -rf sim-out`.
