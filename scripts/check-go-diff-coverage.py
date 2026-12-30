#!/usr/bin/env python3
"""Go 差异覆盖率门禁（仅使用 Python 标准库）。

只统计本分支相对基线**改动/新增**的生产 Go 可执行行：

* 仅 ``internal/modules/**/*.go``；
* 排除测试文件（``*_test.go``）、组合根 ``internal/bootstrap/**`` 与
  ``Code generated ... DO NOT EDIT`` 生成代码；
* 覆盖率来自跨包采集的
  ``go test ./... -count=1 -coverpkg=./... -coverprofile=coverage.out``
  语句块数据（``--collect`` 可由本脚本直接执行该命令）。

判定口径：一条改动行只要被任一已执行（count>0）的覆盖块覆盖即视为覆盖；
注释、空行、纯括号等没有任何覆盖块的非可执行行不计入分母。

退出码：
  0  达到阈值，或没有需要统计的可执行改动行；
  1  覆盖率低于阈值（并打印未覆盖行）；
  2  用法错误、不在 git 仓库、无法解析基线或覆盖率文件等环境错误。

基线解析优先级（显式 ``--base`` 最高）：
  1. ``--base <rev>``；
  2. CI PR 的 ``GITHUB_BASE_SHA``（或由 ``GITHUB_BASE_REF`` 解析的
     ``origin/<base-branch>``）；
  3. ``git merge-base HEAD origin/main``；若结果等于 HEAD，且处于 CI push
     事件（如直接推 main），改用 ``HEAD^`` 统计最近一次提交；
  4. 无 ``origin/main`` 时使用固定基线 ``017f72e4``（仅当本地确有该提交）；
  5. 固定基线也缺失时最后尝试 ``HEAD^``。
"""

from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys
from dataclasses import dataclass, field
from pathlib import Path
from typing import Dict, Iterable, List, Optional, Sequence, Tuple

# 任务既定裁决：组合根（wire 装配）不纳入模块业务逻辑覆盖率门禁。
EXCLUDED_PREFIXES = ("internal/bootstrap/",)
MODULE_PREFIX = "internal/modules/"
GENERATED_MARKER = "Code generated"
# file:startLine.startCol,endLine.endCol numStmt count
COVERAGE_LINE_RE = re.compile(
    r"^(.+):(\d+)\.\d+,(\d+)\.\d+\s+\d+\s+(\d+)\s*$"
)
DEFAULT_FALLBACK_BASE = "017f72e4"
DEFAULT_THRESHOLD = 90.0

# 必须跨包插桩：集成/e2e 测试对 internal/modules 依赖包（含被其他包调用的
# 领域/基础设施实现）的覆盖，只有 -coverpkg=./... 才会写入 profile。
GO_TEST_PACKAGES = "./..."
GO_TEST_COVERPKG = "./..."


class CoverageGateError(Exception):
    """环境或输入不可恢复错误（对应退出码 2）。"""


@dataclass
class CoverageBlock:
    start_line: int
    end_line: int
    count: int


@dataclass
class FileResult:
    path: str
    changed_executable: int = 0
    covered: int = 0
    uncovered_lines: List[int] = field(default_factory=list)


def run_git(repo: Path, args: Sequence[str], check: bool = True) -> subprocess.CompletedProcess:
    """运行 git 命令；check=False 时由调用方检查 returncode。"""
    proc = subprocess.run(
        ["git", "-C", str(repo), *args],
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    if check and proc.returncode != 0:
        raise CoverageGateError(
            f"git {' '.join(args)} 失败（exit {proc.returncode}）："
            f"{proc.stderr.strip() or proc.stdout.strip()}"
        )
    return proc


def build_go_test_command(coverage_path: Path) -> List[str]:
    """返回跨包覆盖率采集命令；--count=1 避免缓存掩盖覆盖率变化。"""
    return [
        "go",
        "test",
        GO_TEST_PACKAGES,
        "-count=1",
        f"-coverpkg={GO_TEST_COVERPKG}",
        f"-coverprofile={coverage_path}",
    ]


def collect_coverage(repo: Path, coverage_path: Path) -> int:
    """运行 go test 并生成覆盖率文件；测试失败时原样返回其退出码。"""
    cmd = build_go_test_command(coverage_path)
    print("[go-diff-coverage] 运行：" + " ".join(cmd))
    proc = subprocess.run(cmd, cwd=str(repo))
    if proc.returncode != 0:
        print(
            f"[go-diff-coverage] go test 失败（exit {proc.returncode}），"
            "不进行覆盖率阈值判定。",
            file=sys.stderr,
        )
        return proc.returncode
    return 0


def resolve_base(repo: Path, explicit: Optional[str]) -> Tuple[str, str]:
    """返回 (基线提交, 解析来源说明)。"""
    head = run_git(repo, ["rev-parse", "HEAD"]).stdout.strip()

    if explicit:
        resolved = run_git(repo, ["rev-parse", "--verify", explicit]).stdout.strip()
        return resolved, f"--base 显式指定（{explicit}）"

    # GitHub Actions pull_request 事件：actions/checkout 已 fetch-depth=0。
    gh_sha = os.environ.get("GITHUB_BASE_SHA", "").strip()
    if gh_sha:
        proc = run_git(repo, ["rev-parse", "--verify", gh_sha], check=False)
        if proc.returncode == 0:
            return proc.stdout.strip(), "GITHUB_BASE_SHA（PR 基线提交）"

    gh_ref = os.environ.get("GITHUB_BASE_REF", "").strip()
    if gh_ref:
        for ref in (f"origin/{gh_ref}", gh_ref):
            proc = run_git(repo, ["rev-parse", "--verify", ref], check=False)
            if proc.returncode == 0:
                return proc.stdout.strip(), f"GITHUB_BASE_REF={gh_ref}（解析为 {ref}）"

    # 常规分支：与 origin/main 的共同祖先。
    origin_main = run_git(
        repo, ["rev-parse", "--verify", "origin/main"], check=False
    )
    if origin_main.returncode == 0 and origin_main.stdout.strip():
        proc = run_git(
            repo, ["merge-base", "HEAD", "origin/main"], check=False
        )
        if proc.returncode == 0 and proc.stdout.strip():
            merge_base = proc.stdout.strip()
            if merge_base != head:
                return merge_base, "git merge-base HEAD origin/main"

            # merge-base 等于 HEAD：常见于直接推送默认分支后，远端 main 已更新，
            # 此时“HEAD 相对 origin/main 无增量”。仅默认分支的 push 事件改为统计父提交，
            # 使 main 上的最近一次提交仍受门禁；特性分支 push（如已合入后再推）或本地
            # 与远端齐平时没有相对 main 的特性增量，返回 merge-base 即空差异。
            is_default_push = (
                os.environ.get("GITHUB_EVENT_NAME", "").lower() == "push"
                and (
                    os.environ.get("GITHUB_REF_NAME", "") == "main"
                    or os.environ.get("GITHUB_REF", "") == "refs/heads/main"
                )
            )
            if is_default_push:
                parent = run_git(
                    repo, ["rev-parse", "--verify", "HEAD^"], check=False
                )
                if parent.returncode == 0 and parent.stdout.strip():
                    return (
                        parent.stdout.strip(),
                        "HEAD^（CI push 到默认分支，merge-base 与 HEAD 相同）",
                    )
            return merge_base, "git merge-base HEAD origin/main（无领先提交）"

    # 本地没有 origin/main（例如浅克隆或未配置远端）：按既定裁决使用固定基线。
    fixed = run_git(
        repo, ["rev-parse", "--verify", DEFAULT_FALLBACK_BASE], check=False
    )
    if fixed.returncode == 0 and fixed.stdout.strip():
        return (
            fixed.stdout.strip(),
            f"固定回退基线 {DEFAULT_FALLBACK_BASE}（origin/main 不可用）",
        )

    # 最后兜底：仅当固定基线也不存在（异常浅克隆）时尝试父提交。
    parent = run_git(repo, ["rev-parse", "--verify", "HEAD^"], check=False)
    if parent.returncode == 0 and parent.stdout.strip():
        return parent.stdout.strip(), "HEAD^（固定基线缺失时的最后兜底）"

    raise CoverageGateError(
        "无法确定差异基线：请用 --base 显式指定，或保证仓库包含 "
        "origin/main、回退提交 " + DEFAULT_FALLBACK_BASE + " 或 HEAD^"
    )


def is_generated(repo: Path, path: str) -> bool:
    """通过 git show 检查 HEAD 版本是否为生成代码（不依赖工作区未提交改动）。"""
    proc = run_git(repo, ["show", f"HEAD:{path}"], check=False)
    if proc.returncode != 0:
        # 新增文件在某些极端情况下尚不存在于 HEAD；非生成文件的概率更高，
        # 且后续 diff 行统计仍会进行。这里不把“读不到”当成生成代码。
        return False
    head_lines = proc.stdout.splitlines()[:20]
    return any(GENERATED_MARKER in line for line in head_lines)


def is_in_scope(path: str, repo: Path) -> bool:
    if not path.endswith(".go") or path.endswith("_test.go"):
        return False
    if not path.startswith(MODULE_PREFIX):
        return False
    if any(path.startswith(prefix) for prefix in EXCLUDED_PREFIXES):
        return False
    if is_generated(repo, path):
        return False
    return True


def changed_added_lines(repo: Path, base: str) -> Dict[str, List[int]]:
    """解析 ``git diff --unified=0``，返回每个文件新增行的新文件行号。"""
    # 不带 HEAD：对比“基线提交 -> 当前工作区”，因此本地未提交/已暂存的修改也纳入。
    # CI 为干净检出，工作区即 HEAD，等价于 base..HEAD。未 git add 的全新未跟踪文件
    # 不会出现在 git diff 中（与普通 git 差异口径一致），提交后即被覆盖。
    diff = run_git(
        repo,
        ["diff", "--unified=0", "--diff-filter=ACMR", base],
    ).stdout

    result: Dict[str, List[int]] = {}
    current_path: Optional[str] = None
    new_line = 0

    for raw in diff.splitlines():
        if raw.startswith("diff --git "):
            current_path = None
            new_line = 0
            continue
        if raw.startswith("+++ "):
            # 形如 "+++ b/internal/modules/x/a.go"；"/dev/null" 不会是新增目标。
            target = raw[4:].strip()
            if target.startswith("b/"):
                target = target[2:]
            current_path = target if target != "/dev/null" else None
            new_line = 0
            continue
        if raw.startswith("@@ "):
            match = re.search(r"\+(\d+)(?:,(\d+))?", raw)
            if match:
                new_line = int(match.group(1))
            continue
        if current_path is None:
            continue
        if raw.startswith("+") and not raw.startswith("+++"):
            if is_in_scope(current_path, repo):
                result.setdefault(current_path, []).append(new_line)
            new_line += 1
        elif raw.startswith("-") and not raw.startswith("---"):
            # 删除行不占用新文件行号。
            continue
        elif raw.startswith("\\"):
            # "\ No newline at end of file"，不推进行号。
            continue
        else:
            # 上下文行（-U0 下通常没有）。
            new_line += 1

    # 仅保留确实有新增行的文件。
    return {path: lines for path, lines in result.items() if lines}


def normalize_coverage_path(file_part: str, repo_root: Path) -> str:
    """把覆盖率记录路径归一化为仓库相对路径。

    可能是绝对文件系统路径，也可能是模块导入路径（如
    ``github.com/dujiao-next/internal/modules/x/a.go``）。后者取第一个
    ``internal/`` 段之后的部分；本门禁只统计 ``internal/modules`` 下文件，
    因此该截断不会误伤目标路径。
    """
    if os.path.isabs(file_part):
        try:
            return Path(file_part).relative_to(repo_root).as_posix()
        except ValueError:
            # 不在当前目录树下时，继续尝试从 internal/ 截断。
            pass
    marker = "internal/"
    idx = file_part.find(marker)
    if idx >= 0:
        return file_part[idx:]
    return file_part


def parse_coverage(
    coverage_path: Path,
    repo_root: Optional[Path] = None,
    wanted: Optional[set] = None,
) -> Dict[str, List[CoverageBlock]]:
    """解析 go test -coverprofile。

    行格式：``file:startLine.startCol,endLine.endCol,numStmt,count``。
    路径会归一化为仓库相对路径。

    ``wanted`` 非空时只保留这些仓库相对路径的块：``-coverpkg=./...`` 会为每个测试二进制
    重复写出大量无关包，全量载入可能达到数百 MB，因此解析后立即丢弃无关块。
    """
    if not coverage_path.is_file():
        raise CoverageGateError(f"覆盖率文件不存在：{coverage_path}")

    base_dir = repo_root or Path.cwd()
    blocks: Dict[str, List[CoverageBlock]] = {}
    with coverage_path.open("r", encoding="utf-8", errors="replace") as handle:
        for line_no, raw in enumerate(handle, 1):
            line = raw.strip()
            if not line or line.startswith("mode:"):
                continue
            # 真实格式（注意 endCol 与语句数之间是空格，不是逗号）：
            #   file:startLine.startCol,endLine.endCol numStmt count
            match = COVERAGE_LINE_RE.match(line)
            if not match:
                # 损坏的覆盖行不能静默忽略，否则会把未覆盖误判为已覆盖。
                raise CoverageGateError(
                    f"覆盖率文件第 {line_no} 行无法解析：{line[:120]}"
                )
            file_part, start_line, end_line, count_text = match.groups()
            start_line = int(start_line)
            end_line = int(end_line)
            count = int(count_text)

            file_path = normalize_coverage_path(file_part, base_dir)
            if wanted is not None and file_path not in wanted:
                continue

            blocks.setdefault(file_path, []).append(
                CoverageBlock(start_line, end_line, count)
            )
    return blocks


def evaluate(
    changed: Dict[str, List[int]],
    coverage: Dict[str, List[CoverageBlock]],
) -> Tuple[List[FileResult], int, int]:
    """统计可执行改动行覆盖情况。返回 (逐文件结果, 已覆盖, 可执行总数)。"""
    file_results: List[FileResult] = []
    total_covered = 0
    total_executable = 0

    for path in sorted(changed):
        blocks = coverage.get(path, [])
        result = FileResult(path=path)
        for line_no in changed[path]:
            covering = [
                block
                for block in blocks
                if block.start_line <= line_no <= block.end_line
            ]
            if not covering:
                # 非可执行行（注释/空行/纯括号等），不计入分母。
                continue
            result.changed_executable += 1
            total_executable += 1
            if any(block.count > 0 for block in covering):
                result.covered += 1
                total_covered += 1
            else:
                result.uncovered_lines.append(line_no)
        if result.changed_executable:
            file_results.append(result)

    return file_results, total_covered, total_executable


def format_report(
    base: str,
    base_source: str,
    threshold: float,
    results: Iterable[FileResult],
    covered: int,
    total: int,
    coverage_file: Path,
) -> str:
    lines: List[str] = []
    lines.append(f"[go-diff-coverage] base={base} ({base_source})")
    lines.append(f"[go-diff-coverage] profile={coverage_file}")

    if total == 0:
        lines.append(
            "[go-diff-coverage] 没有需要统计的可执行生产改动行"
            "（仅测试/生成代码/组合根/非 modules 路径等），跳过阈值判定。"
        )
        return "\n".join(lines)

    percent = covered * 100.0 / total
    below_threshold = covered * 100 < threshold * total
    uncovered_total = sum(len(r.uncovered_lines) for r in results)
    lines.append(
        f"[go-diff-coverage] 改动可执行行覆盖率 "
        f"{covered}/{total} = {percent:.2f}%（阈值 {threshold:.0f}%）"
    )

    if below_threshold:
        # 仅在整体未达标时展开未覆盖行，避免高覆盖文件的零散分支淹没 CI 日志。
        for result in results:
            if not result.uncovered_lines:
                continue
            ratio = result.covered * 100.0 / result.changed_executable
            mark = "低于阈值" if ratio < threshold else "有未覆盖行"
            lines.append(
                f"[go-diff-coverage] {mark} {result.path} "
                f"{result.covered}/{result.changed_executable} = {ratio:.1f}%"
            )
            # 每行单独输出，方便 CI 日志/机器人解析。
            for line_no in result.uncovered_lines:
                lines.append(f"  UNCOVERED {result.path}:{line_no}")
    elif uncovered_total:
        lines.append(
            f"[go-diff-coverage] 阈值已通过；仍有 {uncovered_total} 个改动行未覆盖"
            "（不阻断，可在后续补测）。"
        )

    return "\n".join(lines)


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Go 差异覆盖率门禁（internal/modules 生产代码）"
    )
    parser.add_argument(
        "--base",
        default=None,
        help="差异基线提交/分支；默认按 GITHUB_BASE_SHA、merge-base origin/main、HEAD^、固定回退解析。",
    )
    parser.add_argument(
        "--coverage",
        default="coverage.out",
        help="go test -coverprofile 路径（默认 coverage.out）。",
    )
    parser.add_argument(
        "--threshold",
        type=float,
        default=DEFAULT_THRESHOLD,
        help=f"覆盖率阈值百分比（默认 {DEFAULT_THRESHOLD:.0f}）。",
    )
    parser.add_argument(
        "--collect",
        action="store_true",
        help="先执行 go test -count=1 -coverpkg=./... 生成覆盖率文件（CI 通常单独执行）。",
    )
    parser.add_argument(
        "--repo",
        default=None,
        help="仓库根目录（默认当前工作目录）。",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    repo = Path(args.repo).resolve() if args.repo else Path.cwd().resolve()

    if not (repo / ".git").exists():
        print(f"[go-diff-coverage] 错误：{repo} 不是 git 仓库", file=sys.stderr)
        return 2
    if not 0 <= args.threshold <= 100:
        print("[go-diff-coverage] 错误：--threshold 必须在 0~100 之间", file=sys.stderr)
        return 2

    coverage_path = Path(args.coverage).resolve()
    if args.collect:
        test_rc = collect_coverage(repo, coverage_path)
        if test_rc != 0:
            return test_rc

    try:
        base, base_source = resolve_base(repo, args.base)
        changed = changed_added_lines(repo, base)
        coverage = parse_coverage(
            coverage_path, repo, wanted=set(changed.keys())
        )
        results, covered, total = evaluate(changed, coverage)
        report = format_report(
            base,
            base_source,
            args.threshold,
            results,
            covered,
            total,
            coverage_path,
        )
    except CoverageGateError as exc:
        print(f"[go-diff-coverage] 错误：{exc}", file=sys.stderr)
        return 2

    print(report)

    if total == 0:
        return 0
    if covered * 100 < args.threshold * total:
        print(
            f"[go-diff-coverage] 失败：覆盖率低于 {args.threshold:.0f}% 阈值。"
            "请为新增/修改的生产逻辑补充测试。",
            file=sys.stderr,
        )
        return 1
    print("[go-diff-coverage] 通过。")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
