#!/usr/bin/env bash
# 变异测试（mutation testing）检查：向 mock 后端注入已知缺陷，
# 确认 prototest 的协议用例真的能抓到它们。
#
# 为什么需要这一步：用例全绿只证明「当前实现和用例一致」，不证明「用例有杀伤力」。
# 一个恒真的断言、一个被写错的期望值，同样会让套件显示 PASS。
# 这里用故意写坏的替身反向校验：每个缺陷都必须让套件变红。
#
# 用法（在 go-gateway 目录下）：
#   scripts/mutation-check.sh
#   MUTATIONS="id nonl" scripts/mutation-check.sh
#   GO=/path/to/go scripts/mutation-check.sh
#
# 退出码：0 = 基线通过且每个变异都被抓到；1 = 有用例抓不到缺陷（或基线就红）。
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

GO=${GO:-go}
MUTATIONS=${MUTATIONS:-"id sticky nonl"}
PKG=./prototest

if ! command -v "$GO" >/dev/null 2>&1; then
    echo "找不到 go 命令（可用 GO=/path/to/go 指定）" >&2
    exit 1
fi

fails=0

# 跑一次套件，返回 go test 的退出码；输出只在失败时打印，避免刷屏。
run_suite() {
    local mutate="$1" out
    if [ -n "$mutate" ]; then
        out=$(MOCK_MUTATE="$mutate" "$GO" test "$PKG" -count=1 2>&1)
    else
        out=$(MOCK_MUTATE= "$GO" test "$PKG" -count=1 2>&1)
    fi
    return_code=$?
    if [ "$return_code" -ne 0 ]; then
        printf '%s\n' "$out" | grep -E '^(--- FAIL|    --- FAIL)' | sed 's/^/        /'
    fi
    return "$return_code"
}

echo "== 基线（无注入）：必须通过 =="
if run_suite ""; then
    echo "PASS  基线：套件通过"
else
    echo "FAIL  基线：套件在无缺陷时就不通过，先修好再谈变异测试" >&2
    fails=$((fails + 1))
fi

# 每种缺陷的预期：套件必须失败，并且要打印出抓住它的用例名。
echo
echo "== 变异注入：每种缺陷都必须被抓到 =="
for m in $MUTATIONS; do
    case "$m" in
        id)     desc="响应不回显 id" ;;
        sticky) desc="粘包只回第一条" ;;
        nonl)   desc="响应缺 \\n 分帧" ;;
        *)      desc="未知变异" ;;
    esac
    if run_suite "$m"; then
        echo "FAIL  变异 ${m}（${desc}）：套件仍然全绿 —— 用例抓不到这个缺陷" >&2
        fails=$((fails + 1))
    else
        echo "PASS  变异 ${m}（${desc}）：已被抓到"
    fi
done

echo
if [ "$fails" -eq 0 ]; then
    echo "全部符合预期：基线通过，$(printf '%s' "$MUTATIONS" | wc -w | tr -d ' ') 种缺陷全部被抓到"
    exit 0
fi
echo "有 $fails 项不符合预期" >&2
exit 1
