#!/usr/bin/env python3
"""Task #314 lane perf3 (round 2): group captured responses-websocket exchange records.

Read-only over the captured Rush log corpus under <project>/.rush.
Usage:
    python docs/plans/2026-12-07-ws-failure-counts.py <project> [--log-file <file>]

  <project>      project root whose .rush tree holds the captured logs
  --log-file F   scan only F instead of the corpus globs (synthetic fixtures)

Scans (corpus mode) <project>/.rush/agent-dbs/*/.rush/logs/rush.log and
<project>/.rush/logs/*.log for JSON log lines whose msg is:
  - "responses websocket exchange completed"  (DEBUG; outcome=completed)
  - "responses websocket exchange failed"     (level-dependent, see below)

Level-aware failure semantics:
  - WARN/ERROR "responses websocket exchange failed" -> failure record
  - DEBUG     "responses websocket exchange failed" -> exchange-level
    cancellation (per source, `fail` logs context.Canceled/DeadlineExceeded
    at DEBUG without cause). Counted as a separate cancellation count;
    NEVER classified as `no_close_other_error` and never added to the
    failed total.
  - any other (missing/unexpected) level on that msg -> counted separately
    as unclassified, never as a failure or a cancellation.

Grouping dimensions:
  protocol | age bucket | outcome
  Buckets (minutes, half-open intervals):
    <5min  = [0,5)   5-25min = [5,25)   25-30min = [25,30)   >=30min = [30,inf)
    (a connection age of exactly 30:00.000 falls in >=30min)
  Age basis:
  - failures (WARN/ERROR): age_at_send_ms = conn_age_ms - since_sent_ms
    (both sampled at the same failure event; approximate)
  - completions (DEBUG): logged fields are conn_age_ms and exchange_ms
    (MarkCompleted emits these; there is no since_sent_ms). Age-at-send is
    INFERRED as conn_age_ms - exchange_ms: approximate, since conn_age_ms is
    sampled at completion, not at send. No direct age-at-send field exists
    in either record kind.
  Outcome: completed | eof_or_close1006 | close_1011 | other_close_status |
           no_close_other_error | locally_closed | cancelled
    - locally_closed takes precedence (closed_locally true)
    - cause containing cancellation -> cancelled (failure-level records)
    - close_status 1006 or cause containing EOF -> eof_or_close1006 (includes
      bare EOF without a close frame, close_status 0)
    - close_status 1011 -> close_1011
    - any other nonzero close_status (e.g. 1012) -> other_close_status
    - close_status 0 with a non-EOF cause -> no_close_other_error

No session ids, message text, or machine paths are printed.
"""
import json
import os
import sys
from collections import Counter

sys.dont_write_bytecode = True  # never create __pycache__ beside this script

BUCKETS = [(0, 5, "<5min"), (5, 25, "5-25min"), (25, 30, "25-30min"), (30, float("inf"), ">=30min")]


def bucket(mins):
    # The inferred age of a completion is a difference of two separately
    # truncated durations and can come out slightly negative: never 30+.
    if mins < 0:
        return "<5min"
    for lo, hi, name in BUCKETS:
        if lo <= mins < hi:
            return name
    return ">=30min"


def outcome(rec):
    if rec.get("closed_locally"):
        return "locally_closed"
    cs = rec.get("close_status")
    cause = (rec.get("cause") or "").lower()
    if "cancel" in cause or "canceled" in cause:
        return "cancelled"
    if cs == 1006 or "eof" in cause:
        return "eof_or_close1006"
    if cs == 1011:
        return "close_1011"
    if isinstance(cs, (int, float)) and cs != 0:
        return "other_close_status"
    return "no_close_other_error"


def main():
    args = sys.argv[1:]
    root = None
    log_file = None
    i = 0
    while i < len(args):
        if args[i] == "--log-file":
            log_file = args[i + 1]
            i += 2
        else:
            root = args[i]
            i += 1
    if root is None:
        root = "."

    if log_file:
        paths = [log_file]
        mode = "single-file fixture mode"
    else:
        corpus = os.path.join(root, ".rush")
        paths = []
        dbs = os.path.join(corpus, "agent-dbs")
        if os.path.isdir(dbs):
            for name in sorted(os.listdir(dbs)):
                p = os.path.join(dbs, name, ".rush", "logs", "rush.log")
                if os.path.isfile(p):
                    paths.append(p)
        top = os.path.join(corpus, "logs")
        if os.path.isdir(top):
            for name in sorted(os.listdir(top)):
                p = os.path.join(top, name)
                if os.path.isfile(p) and name.endswith(".log"):
                    paths.append(p)
        mode = "corpus mode (two read-only globs)"

    exchanges = []
    files_with_failed = set()
    files_with_completed = set()
    files_scanned = set()
    cancel_lines = 0
    exchange_cancellations = 0
    unclassified_levels = Counter()
    malformed = 0
    for p in paths:
        files_scanned.add(p)
        with open(p, "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                if "responses websocket exchange" not in line and "context canceled" not in line:
                    continue
                try:
                    rec = json.loads(line)
                except ValueError:
                    malformed += 1
                    continue
                msg = rec.get("msg", "")
                level = rec.get("level", "")
                if msg == "responses websocket exchange failed":
                    if level in ("WARN", "ERROR"):
                        files_with_failed.add(p)
                        exchanges.append(("failed", p, rec))
                    elif level == "DEBUG":
                        # DEBUG: cancellation (no cause logged at DEBUG)
                        exchange_cancellations += 1
                    else:
                        # missing/unexpected level: never a failure or cancellation
                        unclassified_levels[str(level) or "<missing>"] += 1
                elif msg == "responses websocket exchange completed":
                    files_with_completed.add(p)
                    exchanges.append(("completed", p, rec))
                elif "context canceled" in line:
                    cancel_lines += 1

    print(f"scan mode: {mode}")
    print(f"log files scanned: {len(paths)}")
    if not log_file:
        print(f"  class agent-dbs/<lane>/.rush/logs/rush.log: {sum(1 for p in paths if os.sep + 'agent-dbs' + os.sep in p)}")
        print(f"  class .rush/logs/*.log (top-level): {sum(1 for p in paths if os.sep + 'agent-dbs' + os.sep not in p)}")
    print(f"files with WARN/ERROR exchange-failed records: {len(files_with_failed)}")
    print(f"files with DEBUG exchange-completed records: {len(files_with_completed)} (out of {len(files_scanned)} scanned)")
    print(f"failed records (WARN/ERROR exchange failed): {sum(1 for k, _, _ in exchanges if k == 'failed')}")
    print(f"completed records (DEBUG exchange completed): {sum(1 for k, _, _ in exchanges if k == 'completed')}")
    print(f"exchange-level cancellations (DEBUG exchange failed, separate count, not failures): {exchange_cancellations}")
    if unclassified_levels:
        print(f"unclassified 'exchange failed' records (missing/unexpected level, not failures or cancellations): {sum(unclassified_levels.values())} (by level: {dict(sorted(unclassified_levels.items()))})")
    print(f"text-only 'context canceled' lines (no ws fields, not joinable to exchanges): {cancel_lines}")
    print(f"malformed JSON lines skipped: {malformed}")
    print()

    groups = Counter()
    by_protocol = Counter()
    by_outcome = Counter()
    idle_present = Counter()   # idle_before_send_ms >= 0
    idle_absent = Counter()
    idle_vals = []
    send_state_counts = Counter()
    idle_sentinel_xcheck = Counter()   # (idle==-1) x (exchange_seq==1)
    completed_skipped_missing_fields = 0
    for kind, p, rec in exchanges:
        proto = rec.get("protocol", "?")
        age = rec.get("conn_age_ms")
        if kind == "completed":
            # DEBUG completions log conn_age_ms and exchange_ms (no since_sent_ms).
            ems = rec.get("exchange_ms")
            if isinstance(age, (int, float)) and isinstance(ems, (int, float)):
                at_send = age - ems  # INFERRED: approximate age-at-send
                groups[(proto, bucket(at_send / 60000.0), "completed")] += 1
                by_protocol[proto] += 1
                by_outcome["completed"] += 1
            else:
                completed_skipped_missing_fields += 1
            continue
        sent = rec.get("since_sent_ms")
        have_age = isinstance(age, (int, float)) and isinstance(sent, (int, float))
        o = outcome(rec)
        ss = rec.get("send_state")
        send_state_counts[ss if isinstance(ss, str) else "missing"] += 1
        seq = rec.get("exchange_seq")
        ib_raw = rec.get("idle_before_send_ms")
        idle_sentinel_xcheck[("idle=-1" if ib_raw == -1 else "idle>=0",
                              "seq==1" if seq == 1 else "seq!=1")] += 1
        if have_age:
            at_send = age - sent
            b = bucket(at_send / 60000.0)
        else:
            b = "unknown"
        groups[(proto, b, o)] += 1
        by_protocol[proto] += 1
        by_outcome[o] += 1
        ib = rec.get("idle_before_send_ms")
        if isinstance(ib, (int, float)) and ib >= 0:
            idle_present[o] += 1
            idle_vals.append(ib)
        else:
            idle_absent[o] += 1

    print("== protocol x age bucket x outcome (grouped records: completed uses conn_age_ms-exchange_ms [INFERRED], failures use conn_age_ms-since_sent_ms) ==")
    hdr = f"{'protocol':<18} {'age_bucket':<20} {'outcome':<20} count"
    print(hdr)
    for (proto, b, o), n in sorted(groups.items()):
        print(f"{proto:<18} {b:<20} {o:<20} {n}")
    print()
    print("== required outcome dimensions (explicit, zero where empty) ==")
    for o in ["completed", "eof_or_close1006", "close_1011", "other_close_status", "no_close_other_error", "locally_closed", "cancelled"]:
        print(f"{o}: {by_outcome.get(o, 0)}")
    if completed_skipped_missing_fields:
        print(f"completed records lacking protocol/conn_age_ms/exchange_ms (not groupable): {completed_skipped_missing_fields}")
    print(f"exchange-level cancellations (DEBUG, counted separately above, never in these outcome totals): {exchange_cancellations}")
    print()
    print("== totals by protocol ==")
    for k, v in sorted(by_protocol.items()):
        print(f"{k}: {v}")
    print()
    print("== totals by outcome (grouped records) ==")
    for k, v in sorted(by_outcome.items()):
        print(f"{k}: {v}")
    print()
    print("== age bucket totals (grouped; bucket edges: <5min=[0,5) 5-25min=[5,25) 25-30min=[25,30) >=30min=[30,inf) minutes) ==")
    bt = Counter()
    for (_, b, _), n in groups.items():
        bt[b] += n
    for b in ["<5min", "5-25min", "25-30min", ">=30min", "unknown"]:
        if bt.get(b):
            print(f"{b}: {bt[b]}")
    print()
    print("== send_state totals (failed records) ==")
    for k, v in sorted(send_state_counts.items(), key=lambda kv: str(kv[0])):
        print(f"{k}: {v}")
    print()
    print("== idle sentinel x exchange_seq cross-check (failed records) ==")
    for (i2, s), n in sorted(idle_sentinel_xcheck.items()):
        print(f"{i2} & {s}: {n}")
    print()
    print("== idle_before_send_ms availability by outcome ==")
    for o in sorted(set(idle_present) | set(idle_absent)):
        print(f"{o}: measured(idle_before_send_ms>=0)={idle_present.get(o, 0)}  not_measured(-1)={idle_absent.get(o, 0)}")
    if idle_vals:
        vals = sorted(idle_vals)
        n = len(vals)
        if n % 2:
            med = vals[n // 2]
            med_note = "odd sample median"
        else:
            med = (vals[n // 2 - 1] + vals[n // 2]) / 2
            med_note = "even-sample median (mean of middle two)"
        print(f"idle_before_send_ms measured: n={n} min={vals[0]} median={med} ({med_note}) max={vals[-1]}")
        under5 = sum(1 for v in vals if v < 5000)
        print(f"idle_before_send_ms < 5000ms: {under5} of {n}")
    print()
    print("== cross-tab: conn_age_ms at failure 25-30min x age-at-send bucket (failed) ==")
    xt = Counter()
    for kind, p, rec in exchanges:
        if kind != "failed":
            continue
        a = rec.get("conn_age_ms")
        sent = rec.get("since_sent_ms")
        if isinstance(a, (int, float)) and 25 <= a / 60000.0 < 30 and isinstance(sent, (int, float)):
            xt[bucket((a - sent) / 60000.0)] += 1
    for b in ["<5min", "5-25min", "25-30min", ">=30min"]:
        print(f"age_at_send {b}: {xt.get(b, 0)}")
    print()
    print("== cross-tab: send_state=possibly_sent (failed) ==")
    ps = [rec for kind, p, rec in exchanges
          if kind == "failed" and rec.get("send_state") == "possibly_sent"]
    print(f"count: {len(ps)}")
    print(f"by close_status: {dict(Counter(r.get('close_status') for r in ps))}")
    n_fast = sum(1 for r in ps if isinstance(r.get("conn_age_ms"), (int, float))
                 and isinstance(r.get("since_sent_ms"), (int, float))
                 and r["conn_age_ms"] - r["since_sent_ms"] < 80000)
    print(f"age_at_send_ms < 80000: {n_fast} of {len(ps)}")
    print()
    print("== supplementary: conn_age_ms at failure bucket (failed records only; 30:00.000 belongs to >=30min) ==")
    ca = Counter()
    for kind, p, rec in exchanges:
        if kind != "failed":
            continue
        a = rec.get("conn_age_ms")
        ca[bucket(a / 60000.0) if isinstance(a, (int, float)) else "unknown"] += 1
    for b in ["<5min", "5-25min", "25-30min", ">=30min", "unknown"]:
        if ca.get(b):
            print(f"{b}: {ca[b]}")
    print()
    print("== note ==")
    if not by_outcome.get("completed", 0):
        print("Denominator: zero DEBUG 'responses websocket exchange completed' records")
        print("grouped from the corpus, so successful exchanges cannot be counted and")
        print("no failure rate / share comparison is computable. Counts are absolute only.")
    else:
        print("DEBUG completion records present: success denominators per bucket are")
        print("computable above, but success age-at-send is INFERRED (conn_age_ms -")
        print("exchange_ms), approximate; treat bucket comparisons as approximate.")


if __name__ == "__main__":
    main()
