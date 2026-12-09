#!/usr/bin/env bash
# エージェントの「完了」を機械的に判定する検証スクリプト。
# exit 0 = 完了してよい。Stop hook がこれを実行し、失敗中はターンを終わらせない。
# 速いチェックから順に並べる。目安5分以内。遅いE2Eはここに入れない。
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

step() { printf '\n==> %s\n' "$*"; }

if ! command -v go >/dev/null 2>&1; then
  echo "verify.sh: go command not found. Go 1.25+ is required." >&2
  exit 1
fi

if [ ! -f go.mod ]; then
  echo "verify.sh: go.mod not found. Run go mod init to set up project." >&2
  exit 1
fi

step "gofmt"
unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
  echo "verify.sh: 未フォーマットの Go ファイルがあります（gofmt -w で直してください）:" >&2
  echo "$unformatted" >&2
  exit 1
fi

step "go vet"
go vet ./...

# -timeout 60m は当面の安全策（internal/server のテストは 12〜26 分かかる。既定の 10 分では落ちる）。
step "go test"
go test -timeout 60m ./...

step "go build"
go build -v -o /dev/null .
