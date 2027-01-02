#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

go test ./internal/core -run '^Test(Register)?(DisconnectConnection|DisconnectConnectorConnections|ArchiveConnector|DestroyConnector)Workflow(V1|Replay)' -count=1
