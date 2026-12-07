#!/usr/bin/env bash
# Task #315 (lane perf4) — retained-context sizing on a read-only store.
# Usage: bash context-sizing.sh '<sqlite-read-only-uri-of-store>'
#   e.g. DB_URI='file:<PROJECT_DATA_DIR>/rush_store_v1.db?mode=ro'
# Read-only: every sqlite3 call opens the URI given on the command line with
# -readonly and PRAGMA query_only=ON. Nothing is written to the store or to
# any config; aggregate rows only. Session IDs are replaced by sequential
# aliases H1..Hn (not hashes) before printing. Any failing SQLite call makes
# the whole script exit nonzero via the FAIL flag checked at the end.
#
# Estimator reproduction notes (documented approximations of EstimateMsgChars,
# internal/agent/runtime/exec/sessionprompt/agent_prompt.go:204-258):
#   * counted per part: text bytes; tool_call name+input bytes;
#     tool_result content bytes. reasoning / media / finish: 0.
#   * byte lengths via length(CAST(x AS BLOB)) to match Go len() semantics
#     (SQLite length() on TEXT counts Unicode characters, not bytes).
#   * floor of 64 chars only when a message's counted total is zero
#     (agent_prompt.go applies it when the aggregate is zero); 1 token = 4 chars.
#   * known divergences from the real in-memory estimate (see doc):
#     + the static system prompt and tool schemas are not stored as messages
#       and are therefore missing from the estimate;
#     + stored JSON has ~30 bytes of wrapper overhead per part that the
#       in-memory estimator never sees;
#     + the cumulative estimate at a step counts every message row inserted
#       before that step's assistant row (rowid order); rows spliced into the
#       prompt later (notices, pending injections) cannot be distinguished.
set -u
DB_URI="${1:?usage: context-sizing.sh <sqlite-read-only-uri>}"
FAIL=0
q() { sqlite3 -readonly -batch "$DB_URI" "PRAGMA query_only=ON; $1"; }
Q() { q "$@" || FAIL=1; }

declare -A HASHMAP
HASH_N=0
run_hashed() { # $1 = sql returning (session_id, other cols...); aliased rows out
  # in-memory only: raw session IDs never touch a temp file; they live in the
  # shell variable below and are replaced by sequential aliases before printing.
  local sql="$1" out="" line id rest
  out=$(q "$sql") || { FAIL=1; echo "QUERY FAILED" >&2; return 1; }
  while IFS= read -r line; do
    id="${line%%|*}"
    [ -z "$id" ] && continue
    if [ -z "${HASHMAP[$id]:-}" ]; then
      HASH_N=$((HASH_N+1)); HASHMAP[$id]="H$HASH_N"
    fi
  done <<< "$out"
  while IFS= read -r line; do
    id="${line%%|*}"; rest="${line#*|}"
    [ -z "$id" ] && continue
    printf '%s|%s\n' "${HASHMAP[$id]:-$id}" "$rest"
  done <<< "$out"
}

echo "== 0. cohort overview (sessions whose summary_message_id is currently NULL; pointer state only, non-summary rows) =="
Q "SELECT count(DISTINCT m.session_id),
          sum(length(CAST(p.value AS BLOB)))
   FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
   WHERE s.summary_message_id IS NULL AND m.is_summary_message=0;"

echo "== 1. selection: top 10 sessions whose summary_message_id is currently NULL, by retained part bytes =="
run_hashed "WITH b AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes,
            count(*) parts, count(DISTINCT m.id) msgs
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id)
   SELECT session_id, bytes, parts, msgs,
     (SELECT usage_model FROM messages x WHERE x.session_id=b.session_id
        AND x.usage_model IS NOT NULL ORDER BY created_at DESC LIMIT 1) model
   FROM b ORDER BY bytes DESC LIMIT 10;"

echo "== 2. retained bytes by role and part kind, top-10 sessions (per session) =="
run_hashed "WITH top AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id ORDER BY bytes DESC LIMIT 10)
   SELECT t.session_id, m.role, json_extract(p.value,'\$.type'),
          count(*), sum(length(CAST(p.value AS BLOB)))
   FROM top t JOIN messages m ON m.session_id=t.session_id,
        json_each(m.parts) p
   WHERE m.is_summary_message=0
   GROUP BY t.session_id, m.role, json_extract(p.value,'\$.type')
   ORDER BY t.session_id, 5 DESC;"

echo "== 2b. aggregate retained bytes by role and kind, top-10 sessions =="
# media = tool_result parts carrying a nonempty media payload (data.data);
# the query reports that count/bytes explicitly so 'unobserved' is a measured
# zero, not an absence of the check. Plain aggregate (no session_id column),
# so no hashing is involved.
Q "WITH top AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id ORDER BY bytes DESC LIMIT 10),
   k AS (
     SELECT m.role, json_extract(p.value,'\$.type') kind,
            count(*) n, sum(length(CAST(p.value AS BLOB))) b,
            sum(CASE WHEN json_extract(p.value,'\$.type')='tool_result'
                  AND length(json_extract(p.value,'\$.data.data'))>0
                 THEN 1 ELSE 0 END) media_n,
            sum(CASE WHEN json_extract(p.value,'\$.type')='tool_result'
                  AND length(json_extract(p.value,'\$.data.data'))>0
                 THEN length(json_extract(p.value,'\$.data.data')) ELSE 0 END) media_b
     FROM top t JOIN messages m ON m.session_id=t.session_id,
          json_each(m.parts) p
     WHERE m.is_summary_message=0
     GROUP BY m.role, kind)
   SELECT role, kind, n, b, media_n, media_b FROM k ORDER BY b DESC;"

echo "== 3. counted vs ignored bytes, top-10 sessions (estimator view) =="
run_hashed "WITH top AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id ORDER BY bytes DESC LIMIT 10),
   c AS (
     SELECT t.session_id,
       sum(CASE WHEN json_extract(p.value,'\$.type')='text'
            THEN length(CAST(json_extract(p.value,'\$.data.text') AS BLOB))
            WHEN json_extract(p.value,'\$.type')='tool_call'
            THEN length(CAST(json_extract(p.value,'\$.data.name') AS BLOB))
                +length(CAST(json_extract(p.value,'\$.data.input') AS BLOB))
            WHEN json_extract(p.value,'\$.type')='tool_result'
            THEN length(CAST(json_extract(p.value,'\$.data.content') AS BLOB))
            ELSE 0 END) counted,
       sum(CASE WHEN json_extract(p.value,'\$.type')='tool_result'
                 AND length(json_extract(p.value,'\$.data.data'))>0
            THEN length(json_extract(p.value,'\$.data.data')) ELSE 0 END) tr_media,
       sum(CASE WHEN json_extract(p.value,'\$.type')='reasoning'
            THEN length(CAST(p.value AS BLOB)) ELSE 0 END) reasoning,
       sum(length(CAST(p.value AS BLOB))) total
     FROM top t JOIN messages m ON m.session_id=t.session_id,
          json_each(m.parts) p
     WHERE m.is_summary_message=0 GROUP BY t.session_id)
   SELECT session_id, counted, tr_media, reasoning, total FROM c;"

echo "== 4. paired heuristic-vs-reported per assistant step, top-10 sessions =="
# cumulative estimator boundary: messages inserted (rowid) strictly before the
# step's own assistant row, mirroring the request's history as closely as the
# store allows; the step's own row (created at request time, parts streamed
# later) is excluded. created_at is second-resolution; messages.sql pins rowid
# as the deterministic insertion-order tie-breaker.
run_hashed "WITH top AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id ORDER BY bytes DESC LIMIT 10),
   mc0 AS (
     SELECT m.session_id, m.id, m.rowid mrowid,
       COALESCE(SUM(CASE
         WHEN json_extract(p.value,'\$.type')='text'
              THEN length(CAST(json_extract(p.value,'\$.data.text') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_call'
              THEN length(CAST(json_extract(p.value,'\$.data.name') AS BLOB))
                  +length(CAST(json_extract(p.value,'\$.data.input') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_result'
              THEN length(CAST(json_extract(p.value,'\$.data.content') AS BLOB))
         ELSE 0 END),0) c
     FROM messages m, json_each(m.parts) p
     WHERE m.is_summary_message=0
     GROUP BY m.id),
   mc AS (SELECT session_id, id, mrowid,
     CASE WHEN c=0 THEN 64 ELSE c END est_chars FROM mc0),
   steps AS (
     SELECT t.session_id, m.id step_id, m.rowid srowid,
            m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens reported_prompt,
            (SELECT sum(est_chars) FROM mc WHERE mc.session_id=t.session_id
               AND mc.mrowid < m.rowid) cum_chars
     FROM top t JOIN messages m ON m.session_id=t.session_id
     WHERE m.role='assistant' AND m.is_summary_message=0
       AND COALESCE(m.usage_estimated,0)=0
       AND m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens>0)
   SELECT session_id,
     printf('%.1f', avg(cum_chars/4.0 - reported_prompt)) mean_signed_err,
     min(cum_chars/4.0 - reported_prompt) min_signed_err,
     max(cum_chars/4.0 - reported_prompt) max_signed_err,
     printf('%.1f', avg(100.0*(cum_chars/4.0 - reported_prompt)/reported_prompt)) mean_signed_err_pct,
     count(*) steps
   FROM steps WHERE cum_chars IS NOT NULL AND reported_prompt>0
   GROUP BY session_id ORDER BY session_id;"

echo "== 5. last-step detail, top-10 sessions (one row per session) =="
run_hashed "WITH top AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id ORDER BY bytes DESC LIMIT 10),
   mc0 AS (
     SELECT m.session_id, m.id, m.rowid mrowid,
       COALESCE(SUM(CASE
         WHEN json_extract(p.value,'\$.type')='text'
              THEN length(CAST(json_extract(p.value,'\$.data.text') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_call'
              THEN length(CAST(json_extract(p.value,'\$.data.name') AS BLOB))
                  +length(CAST(json_extract(p.value,'\$.data.input') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_result'
              THEN length(CAST(json_extract(p.value,'\$.data.content') AS BLOB))
         ELSE 0 END),0) c
     FROM messages m, json_each(m.parts) p
     WHERE m.is_summary_message=0
     GROUP BY m.id),
   mc AS (SELECT session_id, id, mrowid,
     CASE WHEN c=0 THEN 64 ELSE c END est_chars FROM mc0),
   last AS (
     SELECT t.session_id, max(m.rowid) srowid
     FROM top t JOIN messages m ON m.session_id=t.session_id
     WHERE m.role='assistant' AND m.is_summary_message=0
       AND COALESCE(m.usage_estimated,0)=0
       AND m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens>0
     GROUP BY t.session_id)
   SELECT t.session_id, m.usage_model,
          (SELECT sum(est_chars)/4 FROM mc WHERE mc.session_id=t.session_id
             AND mc.mrowid < last.srowid) est_tokens,
          m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens reported_prompt,
          m.cache_read_tokens cached
   FROM top t JOIN last ON last.session_id=t.session_id
   JOIN messages m ON m.rowid=last.srowid
   ORDER BY t.session_id;"

echo "== 6. summary-row usage (currently linked summary_message_id rows only; NOT lifetime compaction history) =="
Q "SELECT count(*) sessions,
          count(m.id) with_usage_row,
          sum(m.input_tokens) summary_fresh,
          sum(m.cache_read_tokens) summary_cached_read,
          sum(m.cache_creation_tokens) summary_cache_write,
          sum(m.output_tokens) summary_out,
          sum(m.reasoning_tokens) summary_reasoning,
          printf('%.4f', sum(m.cost_usd)) summary_usd_stored
   FROM sessions s JOIN messages m ON m.id=s.summary_message_id;"

echo "== 7. contrast: reasoning-heavy vs text/tool-heavy, summary_message_id currently NULL, last step =="
# classes over ALL sessions with currently NULL summary pointer and >=1M retained bytes.
# Budget note: the store carries no context-window/budget column per session
# (sessions.budget_max_tokens is a delegation cost budget, not a window), so
# rows are matched by usage_model only; the doc states this limitation.
run_hashed "WITH b AS (
     SELECT m.session_id, sum(length(CAST(p.value AS BLOB))) bytes
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id HAVING bytes>=1000000),
   k AS (
     SELECT m.session_id, json_extract(p.value,'\$.type') kind,
            sum(length(CAST(p.value AS BLOB))) kb
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id, kind),
   mc0 AS (
     SELECT m.session_id, m.id, m.rowid mrowid,
       COALESCE(SUM(CASE
         WHEN json_extract(p.value,'\$.type')='text'
              THEN length(CAST(json_extract(p.value,'\$.data.text') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_call'
              THEN length(CAST(json_extract(p.value,'\$.data.name') AS BLOB))
                  +length(CAST(json_extract(p.value,'\$.data.input') AS BLOB))
         WHEN json_extract(p.value,'\$.type')='tool_result'
              THEN length(CAST(json_extract(p.value,'\$.data.content') AS BLOB))
         ELSE 0 END),0) c
     FROM messages m, json_each(m.parts) p
     WHERE m.is_summary_message=0 GROUP BY m.id),
   mc AS (SELECT session_id, id, mrowid,
     CASE WHEN c=0 THEN 64 ELSE c END est_chars FROM mc0),
   cls AS (
     SELECT b.session_id, b.bytes,
       (SELECT kb FROM k WHERE k.session_id=b.session_id AND kind='reasoning')*1.0/b.bytes rshare,
       (SELECT sum(length(json_extract(p2.value,'\$.data.data')))
          FROM messages m2, json_each(m2.parts) p2
          WHERE m2.session_id=b.session_id AND m2.is_summary_message=0
            AND json_extract(p2.value,'\$.type')='tool_result'
            AND length(json_extract(p2.value,'\$.data.data'))>0)*1.0/b.bytes mshare,
       (SELECT usage_model FROM messages x WHERE x.session_id=b.session_id
          AND x.usage_model IS NOT NULL ORDER BY created_at DESC LIMIT 1) model
     FROM b),
   tagged AS (
     SELECT *, CASE WHEN rshare>=0.25 OR mshare>=0.25 THEN 'media_or_reasoning'
                    ELSE 'text_tool' END class FROM cls),
   laststep AS (
     SELECT t.session_id, max(m.rowid) srowid
     FROM tagged t JOIN messages m ON m.session_id=t.session_id
     WHERE m.role='assistant' AND m.is_summary_message=0
       AND COALESCE(m.usage_estimated,0)=0
       AND m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens>0
     GROUP BY t.session_id)
   SELECT tagged.session_id, tagged.class, tagged.model, tagged.bytes,
          printf('%.3f', tagged.rshare) rshare,
          printf('%.3f', tagged.mshare) mshare,
          m.usage_model step_model,
          m.input_tokens+m.cache_read_tokens+m.cache_creation_tokens reported,
          (SELECT sum(est_chars)/4 FROM mc WHERE mc.session_id=tagged.session_id
             AND mc.mrowid < ls.srowid) est
   FROM tagged JOIN laststep ls ON ls.session_id=tagged.session_id
   JOIN messages m ON m.rowid=ls.srowid
   ORDER BY tagged.class, tagged.bytes DESC LIMIT 20;"

echo "== 3b. TEXT-length vs byte-length divergence on the counted fields (top 10) =="
# Go's len() counts UTF-8 bytes; SQLite length() on TEXT counts Unicode
# characters. Same expression measured both ways over exactly the fields the
# estimator counts, across the top-10 sessions.
Q "WITH top AS (
     SELECT m.session_id
     FROM messages m JOIN sessions s ON s.id=m.session_id, json_each(m.parts) p
     WHERE s.summary_message_id IS NULL AND m.is_summary_message=0
     GROUP BY m.session_id
     ORDER BY sum(length(CAST(p.value AS BLOB))) DESC LIMIT 10),
   f AS (
     SELECT json_extract(p.value,'\$.data.text') t,
            json_extract(p.value,'\$.data.name') n1,
            json_extract(p.value,'\$.data.input') n2,
            json_extract(p.value,'\$.data.content') n3
     FROM top t JOIN messages m ON m.session_id=t.session_id,
          json_each(m.parts) p
     WHERE m.is_summary_message=0)
   SELECT sum(COALESCE(length(t),0)+COALESCE(length(n1),0)
             +COALESCE(length(n2),0)+COALESCE(length(n3),0)) chars_sqlite_text,
          sum(COALESCE(length(CAST(t AS BLOB)),0)+COALESCE(length(CAST(n1 AS BLOB)),0)
             +COALESCE(length(CAST(n2 AS BLOB)),0)+COALESCE(length(CAST(n3 AS BLOB)),0)) bytes_go_len
   FROM f;"

echo "== 8. store-wide image-MIME part check (all sessions, all rows) =="
# image-bearing representations in the stored codec: a part whose payload
# carries an image MIME type (tool_result media under \$.data.mime_type,
# binary/image_url parts under \$.data.mime_type), plus binary/image_url
# part types themselves.
Q "SELECT count(*) image_mime_parts,
          count(DISTINCT m.session_id) sessions_with_image_parts
   FROM messages m, json_each(m.parts) p
   WHERE json_extract(p.value,'\$.data.mime_type') LIKE 'image/%'
      OR json_extract(p.value,'\$.mime_type') LIKE 'image/%'
      OR json_extract(p.value,'\$.type') IN ('binary','image_url');"

echo "== done =="
# explicit final exit: a failed SQLite call anywhere must make the whole
# script exit nonzero; the trailing echo above cannot mask it.
exit "$FAIL"
