#!/usr/bin/env python3
"""Validate rule-set examples against rule.v1.schema.json.

Usage:  python3 -m pip install jsonschema   (once)
        python3 docs/schema/check.py

Valid examples (examples/*.json) must pass. Invalid cases (invalid/*.json)
with checked_by=schema must fail at expect_path; the script prints each
error the way the publish API reports it: JSON path, problem, what is
allowed. Cases with checked_by=compiler are semantic rules enforced by the
phase-1 compiler; they are listed here and become its test fixtures.
"""
import glob, json, os, sys
import jsonschema

HERE = os.path.dirname(os.path.abspath(__file__))
schema = json.load(open(os.path.join(HERE, "rule.v1.schema.json")))
jsonschema.Draft202012Validator.check_schema(schema)
V = jsonschema.Draft202012Validator(schema)

def path(e):
    return "/" + "/".join(str(p) for p in e.absolute_path) if e.absolute_path else "/"

def explain(e):
    allowed = ""
    if e.validator in ("enum", "const"):
        allowed = f"; allowed: {e.validator_value}"
    elif e.validator in ("minimum", "maximum", "minItems", "maxItems", "pattern", "type"):
        allowed = f"; {e.validator}: {e.validator_value}"
    msg = e.message if len(e.message) <= 140 else e.message[:137] + "..."
    return f"{path(e)}: {msg}{allowed}"

def leaf_errors(e):
    # oneOf/anyOf: report the errors of the branch the document meant (the one
    # whose "type" const matched), so the message points at the real field.
    if not e.context:
        return [e]
    branches = {}
    for c in e.context:
        branches.setdefault(c.schema_path[0], []).append(c)
    meant = [b for b in branches.values() if not any(c.validator == "const" for c in b)]
    chosen = meant[0] if len(meant) == 1 else [c for b in branches.values() for c in b]
    return [x for c in chosen for x in leaf_errors(c)]

fail = 0
for f in sorted(glob.glob(os.path.join(HERE, "examples", "*.json"))):
    errs = list(V.iter_errors(json.load(open(f))))
    print(("PASS " if not errs else "FAIL ") + os.path.relpath(f, HERE))
    for e in errs:
        print("     " + explain(e)); fail += 1

compiler = []
for f in sorted(glob.glob(os.path.join(HERE, "invalid", "*.json"))):
    case = json.load(open(f)); name = os.path.relpath(f, HERE)
    if case["checked_by"] != "schema":
        compiler.append((name, case)); continue
    errs = [l for e in V.iter_errors(case["document"]) for l in leaf_errors(e)]
    hit = [e for e in errs if path(e).startswith(case["expect_path"])
           or case["expect"] in e.message or case["expect"] == e.validator]
    if errs and hit:
        print(f"PASS {name} rejected -> {explain(hit[0])}")
    else:
        fail += 1
        print(f"FAIL {name}: expected an error at {case['expect_path']} ({case['expect']}), got {[explain(e) for e in errs] or 'accepted'}")

print(f"\n{len(compiler)} compiler-level cases (phase 1 fixtures):")
for name, c in compiler:
    print(f"  {name}: {c['expect_path']}: {c['expect']}")
# catalog.v1 (docs/schema/catalog/): examples pass; invalid cases checked by
# the schema fail at expect_path; decoder cases are internal/catalog fixtures.
CV = jsonschema.Draft202012Validator(json.load(open(os.path.join(HERE, "catalog.v1.schema.json"))))
for f in sorted(glob.glob(os.path.join(HERE, "catalog", "examples", "*.json"))):
    errs = list(CV.iter_errors(json.load(open(f))))
    print(("PASS " if not errs else "FAIL ") + os.path.relpath(f, HERE))
    for e in errs:
        print("     " + explain(e)); fail += 1
decoder = []
for f in sorted(glob.glob(os.path.join(HERE, "catalog", "invalid", "*.json"))):
    case = json.load(open(f)); name = os.path.relpath(f, HERE)
    if case["checked_by"] != "schema":
        decoder.append((name, case)); continue
    errs = [l for e in CV.iter_errors(case["document"]) for l in leaf_errors(e)]
    hit = [e for e in errs if path(e).startswith(case["expect_path"])]
    if hit:
        print(f"PASS {name} rejected -> {explain(hit[0])}")
    else:
        fail += 1
        print(f"FAIL {name}: expected an error at {case['expect_path']}, got {[explain(e) for e in errs] or 'accepted'}")
print(f"\n{len(decoder)} decoder-level catalog cases (internal/catalog fixtures):")
for name, c in decoder:
    print(f"  {name}: {c['expect_path']}")

print("\nRESULT:", "OK" if not fail else f"{fail} failure(s)")
sys.exit(1 if fail else 0)
