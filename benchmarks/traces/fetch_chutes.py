#!/usr/bin/env python3
"""Slice models and time windows from the Chutes production trace into CSV.

The upstream Chutes dataset (`harvardMadsys/chutes_metadata`, CC BY 4.0) is
distributed as 45 Parquet shards (~91 GB, 6.12 B requests across 9,174 models).
This helper uses DuckDB to query the Parquet files directly on Hugging Face (or
a local mirror) and export a single-model or multi-model slice as a plain CSV
that `analyze_trace.py` and `plot_traces.py` read out of the box.

Dependency: `duckdb` (`pip install duckdb`). Use `--print-sql` to inspect the
generated query without running DuckDB.

Examples:
    # List the busiest models in chute_models
    python3 fetch_chutes.py list-models --limit 20
    python3 fetch_chutes.py list-models --search DeepSeek

    # Export one model from shards 0-2 into a local CSV (auto-detected as `chutes`)
    python3 fetch_chutes.py extract \
        --chute-id 0d7184a2-32a3-53e0-9607-058c37edaab5 \
        --shards 0-2 \
        --out ~/.cache/aibrix-traces/chutes_qwen3_32b.csv

    # Export by model name over a relative day window, keeping chat endpoints only
    python3 fetch_chutes.py extract \
        --model "Qwen/Qwen3-32B" \
        --function chat --function chat_stream \
        --start-day 0 --end-day 7 \
        --shards 0-1 \
        --out ~/.cache/aibrix-traces/chutes_qwen3_7d.csv
"""

from __future__ import annotations

import argparse
import json
import os
import sys

HF_DATASET_ROOT = "hf://datasets/harvardMadsys/chutes_metadata"
TOTAL_SHARDS = 45
OUTPUT_COLUMNS = (
    "invocation_id",
    "function_name",
    "chute_id",
    "user_id",
    "rehash_round",
    "instance_id",
    "started_at",
    "completed_at",
    "it",
    "ot",
    "ct",
    "ttft",
)


def _sql_quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def parse_shards(spec: str | None) -> list[int] | None:
    """Parse a shard selector such as '0', '0-2', or '0,3-5' into sorted indices."""
    if spec is None or spec.strip() == "":
        return None
    indices: set[int] = set()
    for part in spec.split(","):
        token = part.strip()
        if not token:
            continue
        if "-" in token:
            lo_s, hi_s = token.split("-", 1)
            try:
                lo, hi = int(lo_s), int(hi_s)
            except ValueError as exc:
                raise SystemExit(f"invalid shard range {token!r}: expected integers like 0-2") from exc
            if lo > hi:
                raise SystemExit(f"invalid shard range {token!r}: start > end")
            for idx in range(lo, hi + 1):
                if not 0 <= idx < TOTAL_SHARDS:
                    raise SystemExit(f"shard index {idx} out of range 0..{TOTAL_SHARDS - 1}")
                indices.add(idx)
        else:
            try:
                idx = int(token)
            except ValueError as exc:
                raise SystemExit(f"invalid shard index {token!r}: expected integer") from exc
            if not 0 <= idx < TOTAL_SHARDS:
                raise SystemExit(f"shard index {idx} out of range 0..{TOTAL_SHARDS - 1}")
            indices.add(idx)
    if not indices:
        raise SystemExit(f"empty shard specification: {spec!r}")
    return sorted(indices)


def models_parquet_path(source: str | None) -> str:
    root = (source or HF_DATASET_ROOT).rstrip("/")
    return f"{root}/data/chute_models.parquet"


def trace_parquet_paths(source: str | None, shards: list[int] | None) -> list[str]:
    root = (source or HF_DATASET_ROOT).rstrip("/")
    if shards is None:
        return [f"{root}/data/trace/train-*.parquet"]
    return [f"{root}/data/trace/train-{idx:05d}-of-{TOTAL_SHARDS:05d}.parquet" for idx in shards]


def build_list_models_sql(source: str | None, search: str | None, limit: int) -> str:
    src = _sql_quote(models_parquet_path(source))
    clauses = []
    if search:
        clauses.append(f"lower(name) LIKE {_sql_quote('%' + search.lower() + '%')}")
    where = f"\nWHERE {' AND '.join(clauses)}" if clauses else ""
    return (
        "SELECT chute_id, name, invocation_count, supported_gpus\n"
        f"FROM read_parquet({src}){where}\n"
        "ORDER BY invocation_count DESC\n"
        f"LIMIT {int(limit)}"
    )


def build_extract_sql(
    paths: list[str],
    chute_ids: list[str],
    functions: list[str],
    start_day: float | None,
    end_day: float | None,
    require_tokens: bool,
    limit: int | None,
) -> str:
    if len(paths) == 1:
        source_expr = f"read_parquet({_sql_quote(paths[0])})"
    else:
        quoted = ", ".join(_sql_quote(p) for p in paths)
        source_expr = f"read_parquet([{quoted}])"

    clauses: list[str] = []
    if chute_ids:
        quoted_ids = ", ".join(_sql_quote(cid) for cid in chute_ids)
        clauses.append(f"chute_id IN ({quoted_ids})")
    if functions:
        quoted_fns = ", ".join(_sql_quote(fn) for fn in functions)
        clauses.append(f"function_name IN ({quoted_fns})")
    if start_day is not None:
        start_us = int(round(start_day * 86400 * 1_000_000))
        clauses.append(f"started_at >= (TIMESTAMP '1970-01-01 00:00:00' + INTERVAL ({start_us}) MICROSECOND)")
    if end_day is not None:
        end_us = int(round(end_day * 86400 * 1_000_000))
        clauses.append(f"started_at < (TIMESTAMP '1970-01-01 00:00:00' + INTERVAL ({end_us}) MICROSECOND)")
    if require_tokens:
        clauses.append("it IS NOT NULL AND ot IS NOT NULL AND NOT isnan(it) AND NOT isnan(ot)")

    cols = ", ".join(OUTPUT_COLUMNS)
    where = f"\nWHERE {' AND '.join(clauses)}" if clauses else ""
    lim = f"\nLIMIT {int(limit)}" if limit else ""
    return f"SELECT {cols}\nFROM {source_expr}{where}\nORDER BY started_at{lim}"


def _connect_duckdb():
    try:
        import duckdb  # type: ignore[import-not-found]
    except ImportError as exc:
        raise SystemExit(
            "duckdb is required to query Chutes Parquet files. Install it with: pip install duckdb"
        ) from exc
    con = duckdb.connect()
    return con


def _resolve_model_names(con, source: str | None, model_names: list[str]) -> list[str]:
    if not model_names:
        return []
    src = _sql_quote(models_parquet_path(source))
    resolved: list[str] = []
    for name in model_names:
        rows = con.execute(
            f"SELECT chute_id, name, invocation_count FROM read_parquet({src}) "
            f"WHERE name = {_sql_quote(name)} ORDER BY invocation_count DESC"
        ).fetchall()
        if not rows:
            raise SystemExit(
                f"no chute_id found for model {name!r}; run `fetch_chutes.py list-models --search ...` to inspect names"
            )
        if len(rows) > 1:
            choices = ", ".join(f"{r[0]} ({r[2]:,} reqs)" for r in rows[:5])
            raise SystemExit(
                f"model {name!r} maps to multiple chute_ids ({choices}); pass --chute-id explicitly"
            )
        resolved.append(rows[0][0])
    return resolved


def cmd_list_models(args) -> None:
    sql = build_list_models_sql(args.source, args.search, args.limit)
    if args.print_sql:
        print(sql)
        return
    con = _connect_duckdb()
    rows = con.execute(sql).fetchall()
    if args.json:
        out = [
            {
                "chute_id": r[0],
                "name": r[1],
                "invocation_count": r[2],
                "supported_gpus": r[3],
            }
            for r in rows
        ]
        print(json.dumps(out, indent=2, ensure_ascii=False))
        return
    print(f"{'chute_id':38s} {'requests':>14s}  name")
    print("-" * 90)
    for chute_id, name, count, _gpus in rows:
        print(f"{chute_id:38s} {int(count or 0):14,d}  {name}")


def cmd_extract(args) -> None:
    shards = parse_shards(args.shards)
    paths = trace_parquet_paths(args.source, shards)

    if args.print_sql:
        if args.model and not args.chute_id:
            print("-- Note: --model resolution requires querying chute_models.parquet at runtime.", file=sys.stderr)
        sql = build_extract_sql(
            paths=paths,
            chute_ids=args.chute_id or [],
            functions=args.function or [],
            start_day=args.start_day,
            end_day=args.end_day,
            require_tokens=args.require_tokens,
            limit=args.limit,
        )
        print(sql)
        return

    if not args.out:
        raise SystemExit("--out is required unless --print-sql is set")

    con = _connect_duckdb()
    chute_ids = list(args.chute_id or [])
    chute_ids.extend(_resolve_model_names(con, args.source, args.model or []))

    if not chute_ids and not args.allow_all_models:
        raise SystemExit(
            "specify at least one --chute-id or --model (or pass --allow-all-models to export mixed platform traffic)"
        )

    sql = build_extract_sql(
        paths=paths,
        chute_ids=chute_ids,
        functions=args.function or [],
        start_day=args.start_day,
        end_day=args.end_day,
        require_tokens=args.require_tokens,
        limit=args.limit,
    )

    out_path = os.path.abspath(os.path.expanduser(args.out))
    os.makedirs(os.path.dirname(out_path), exist_ok=True)
    copy_sql = f"COPY (\n{sql}\n) TO {_sql_quote(out_path)} (HEADER, DELIMITER ',')"
    con.execute(copy_sql)

    row_count = con.execute(f"SELECT count(*) FROM read_csv_auto({_sql_quote(out_path)})").fetchone()[0]
    print(f"wrote {row_count:,} rows to {out_path}", file=sys.stderr)


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        description=__doc__,
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    sub = p.add_subparsers(dest="cmd", required=True)

    p_list = sub.add_parser("list-models", help="list models from chute_models.parquet by invocation count")
    p_list.add_argument("--source", default=None, help=f"local mirror directory or URI (default {HF_DATASET_ROOT})")
    p_list.add_argument("--search", default=None, help="case-insensitive substring match on model name")
    p_list.add_argument("--limit", type=int, default=20, help="maximum models to show (default 20)")
    p_list.add_argument("--json", action="store_true", help="emit JSON instead of a table")
    p_list.add_argument("--print-sql", action="store_true", help="print DuckDB SQL and exit without querying")
    p_list.set_defaults(func=cmd_list_models)

    p_ext = sub.add_parser("extract", help="export a filtered Chutes trace slice to CSV")
    p_ext.add_argument("--source", default=None, help=f"local mirror directory or URI (default {HF_DATASET_ROOT})")
    p_ext.add_argument(
        "--shards",
        default=None,
        help=f"shard indices/ranges to scan (e.g. '0-2' or '0,40-44', out of 0..{TOTAL_SHARDS - 1}); omit to scan all",
    )
    p_ext.add_argument("--chute-id", action="append", help="filter by chute_id (repeatable)")
    p_ext.add_argument("--model", action="append", help="exact model name from chute_models.parquet (repeatable)")
    p_ext.add_argument(
        "--allow-all-models",
        action="store_true",
        help="allow exporting without --chute-id/--model (mixed 9,174-model traffic)",
    )
    p_ext.add_argument("--function", action="append", help="filter by function_name, e.g. chat, chat_stream (repeatable)")
    p_ext.add_argument("--start-day", type=float, default=None, help="keep rows with started_at >= this relative day")
    p_ext.add_argument("--end-day", type=float, default=None, help="keep rows with started_at < this relative day")
    p_ext.add_argument(
        "--include-null-tokens",
        dest="require_tokens",
        action="store_false",
        default=True,
        help="keep rows where it or ot is NULL/NaN (dropped by default)",
    )
    p_ext.add_argument("--limit", type=int, default=None, help="cap exported rows (useful for quick sampling)")
    p_ext.add_argument("--out", help="destination .csv or .csv.gz path")
    p_ext.add_argument("--print-sql", action="store_true", help="print DuckDB SQL and exit without querying")
    p_ext.set_defaults(func=cmd_extract)

    return p


def main() -> None:
    args = build_parser().parse_args()
    args.func(args)


if __name__ == "__main__":
    main()
