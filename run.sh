#!/bin/sh
set -eu

cd -- "$(dirname -- "$0")"
exec go run . -config data/config.toml
