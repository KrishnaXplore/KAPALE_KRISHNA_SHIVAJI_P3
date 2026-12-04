#!/usr/bin/env bash
# Creates the harness-only CP-SAT environment (.cache/cpsat-venv, gitignored)
# used by harness/solvers/cpsat. Production never depends on it.
set -euo pipefail
cd "$(dirname "$0")/.."
python3 -m venv .cache/cpsat-venv
.cache/cpsat-venv/bin/pip install -q --upgrade pip
.cache/cpsat-venv/bin/pip install -q -r harness/solvers/cpsat/requirements.txt
.cache/cpsat-venv/bin/python -c 'import ortools; print("ortools", ortools.__version__)'
