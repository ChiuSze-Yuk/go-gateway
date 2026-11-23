#!/usr/bin/env bash
# 一条命令跑完全部检查（CI 的本地等价物，云机上也能直接用）。
#
# 用法（在 go-gateway 目录下）：
#   scripts/check-all.sh
#   SKIP_RACE=1 scripts/check-all.sh     # 机器缺 gcc（-race 需要 cgo）时跳过竞态检测
#   GO=/path/to/go scripts/check-all.sh  # go 不在 PATH 时指定
#
# 顺序按「便宜的先跑」：格式 → 静态检查 → 单测 → 竞态 → 变异 → 交叉编译 → 脚本语法。
set -euo pipefail

cd "$(dirname "$0")/.." || exit 1

GO=${GO:-go}
if ! command -v "$GO" >/dev/null 2>&1; then
    echo "找不到 go 命令（可用 GO=/path/to/go 指定）" >&2
    exit 1
fi

echo "== 1/7 gofmt =="
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
    echo "以下文件未格式化：" >&2
    echo "$unformatted" >&2
    exit 1
fi
echo "OK"

echo "== 2/7 go vet =="
"$GO" vet ./...
echo "OK"

echo "== 3/7 单元测试 + 协议一致性测试 =="
"$GO" test ./... -count=1
echo "OK"

echo "== 4/7 竞态检测 =="
if [ "${SKIP_RACE:-0}" = "1" ]; then
    echo "SKIP（SKIP_RACE=1）"
else
    "$GO" test ./... -count=1 -race
    echo "OK"
fi

echo "== 5/7 变异检查（用例是否真能抓到缺陷）=="
bash scripts/mutation-check.sh
echo "OK"

echo "== 6/7 交叉编译 linux/amd64 =="
for pkg in "gw:." "bench:./bench" "mock:./mock"; do
    name=${pkg%%:*}
    path=${pkg#*:}
    GOOS=linux GOARCH=amd64 CGO_ENABLED=0 "$GO" build -o /dev/null "$path"
    echo "OK  ${name}"
done

echo "== 7/7 脚本语法 =="
for f in scripts/*.sh; do
    bash -n "$f"
done
echo "OK"

echo
echo "全部检查通过"
