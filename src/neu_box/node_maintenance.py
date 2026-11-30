"""neuboxd 的内嵌本机维护模式（隐藏入口）。

``neuboxd`` 作为 systemd 服务时只跑 ``serve``；本模块是独立的一次性短进程：

    neuboxd [--config CFG] __node_maintenance__ <action> [args...]

它由 ``neubox node ...`` 在本机按动作调用，不启动后台服务、不提供远程管理员
接口，也不改变 daemon 的公开命令面。维护实现沿用原有模块（setup/pause/
resume/db/sandbox/test），因此不需要第二份 Python 运行时。
"""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
from pathlib import Path

from neu_box.config import env_int, load_role_environment, sandbox_executable_path
from neu_box.maintenance.markers import clear_pause_marker
from neu_box.maintenance.pause import SERVICE, control_worker, pause
from neu_box.maintenance.docker_config import verify_docker_ready
from neu_box.maintenance.setup import setup
from neu_box.migrations.cli import add_database_commands, run_database_command
from neu_box.storage import (
    MIGRATIONS_PACKAGE,
    REQUIRED_COLUMNS,
    REQUIRED_INDEXES,
    database_path,
)


ACCEPTANCE = Path("/usr/libexec/neu-box/tests/neu-box-deployment-tests")

# setup 返回 2 表示"已装好但未就绪"（Docker 配置需要重启才生效、调度仍暂停）。
# neubox 会把它当作未完成而不是失败，并提示重启 Docker 后 resume。
SETUP_INCOMPLETE = 2

ACTIONS = ("setup", "pause", "resume", "db", "sandbox", "test")

# 自检是只读探针：打包/部署侧用它确认这个可执行文件真的是能维护本机的 Worker，
# 而不是只看退出码。它不做任何写操作、不需要 root、不启动服务。
SELF_CHECK_CAPABILITIES = (
    "node-local-maintenance",
    "worker-api-v2",
    "sandbox-v2",
    "containers-v2",
)


def parser(prog: str = "neubox node") -> argparse.ArgumentParser:
    result = argparse.ArgumentParser(
        prog=prog,
        description="Neu Box 本机维护模式（由 neubox node 调用）",
    )
    result.add_argument(
        "--config",
        help="环境配置文件；默认使用 NEU_BOX_CONFIG 或 /etc/neu-box/worker.env",
    )
    commands = result.add_subparsers(dest="command", required=True)

    setup_parser = commands.add_parser(
        "setup", help="配置容器运行时、迁移数据库并启动 Worker",
    )
    setup_parser.add_argument(
        "--timeout", type=int, default=60,
        help="等待健康检查的秒数，默认 60",
    )
    setup_parser.add_argument(
        "--real-runc",
        help="runc 的实际路径；默认自动查找，非标准安装路径可指定",
    )
    setup_parser.add_argument(
        "--restart-docker", action="store_true",
        help="Docker 配置需要生效时自动重启；默认交互确认，非交互环境默认暂缓",
    )

    pause_parser = commands.add_parser(
        "pause", help="等待任务结束，备份数据并停止 Worker",
    )
    pause_parser.add_argument(
        "--timeout", type=int, default=0,
        help="等待秒数；0 表示不限时",
    )

    commands.add_parser("resume", help="恢复仍在运行的 Worker 调度")
    self_check = commands.add_parser(
        "self-check",
        help="只读自检：报告角色、API 版本、schema 与能力（供打包与排错）",
    )
    self_check.add_argument(
        "--json", action="store_true", help="输出机器可读 JSON",
    )
    add_database_commands(commands)

    sandbox = commands.add_parser(
        "sandbox", help="运行设备沙盒管理命令", add_help=False,
    )
    sandbox.add_argument("args", nargs=argparse.REMAINDER)

    test = commands.add_parser(
        "test", help="运行部署后实机验收套件", add_help=False,
    )
    test.add_argument("args", nargs=argparse.REMAINDER)

    return result


def _self_check(as_json: bool) -> int:
    """只读探针：不建库、不写文件、不读宿主数据库、不连 Worker。

    报告的是**包自带**的目标 schema（迁移文件的最大编号）与协议/能力。它刻意
    不接触 database_path()：打包机和新旧维护模式判定都不应该依赖宿主机的
    数据库权限或迁移历史。需要看本机库状态时用 `neubox node db status` 或
    `neubox node status` 的 health 摘要。
    """
    import json

    from neu_box import API_VERSION, __version__
    from neu_box.migrations.engine import discover_migrations

    migrations = discover_migrations(MIGRATIONS_PACKAGE)
    latest = migrations[-1].version if migrations else 0
    payload = {
        "component": "neuboxd",
        "role": "worker",
        "version": __version__,
        "api_version": API_VERSION,
        "schema_version": latest,
        "maintenance_mode": "embedded",
        "actions": list(ACTIONS),
        "capabilities": list(SELF_CHECK_CAPABILITIES),
    }
    if as_json:
        print(json.dumps(payload, ensure_ascii=False, indent=2))
    else:
        print(f"role: {payload['role']}")
        print(f"version: {payload['version']}")
        print(f"api_version: {payload['api_version']}")
        print(f"schema_version: {payload['schema_version']}")
        print(f"maintenance: {payload['maintenance_mode']}")
        print("capabilities: " + ", ".join(payload["capabilities"]))
    return 0


def _run_control(command: str, args: argparse.Namespace, config) -> int:
    if command == "resume":
        port = env_int("NEU_BOX_PORT", 59075)
        verify_docker_ready()
        control_worker("resume", port)
        clear_pause_marker()
        return 0
    if args.timeout < 0 or (command == "setup" and args.timeout == 0):
        raise ValueError("pause 超时必须 >= 0；setup 超时必须 > 0")
    port = env_int("NEU_BOX_PORT", 59075)
    if command == "pause":
        pause(port, args.timeout, config)
        return 0
    complete = setup(
        None, args.timeout, config, real_runc=args.real_runc,
        restart_docker=True if args.restart_docker else None,
    )
    return 0 if complete else SETUP_INCOMPLETE


def _run_database(args: argparse.Namespace) -> int:
    return run_database_command(
        args,
        role="worker",
        database=database_path(),
        migrations_package=MIGRATIONS_PACKAGE,
        required_columns=REQUIRED_COLUMNS,
        required_indexes=REQUIRED_INDEXES,
        service=SERVICE,
    )


def _exec_or_fail(path: Path, args: list[str]) -> int:
    try:
        os.execv(str(path), [str(path), *args])
    except OSError as exc:
        print(f"neubox node: 无法执行 {path}: {exc}", file=sys.stderr)
        return 1
    return 0  # pragma: no cover - execv 不返回


def main(argv: list[str] | None = None, *, prog: str = "neubox node") -> int:
    raw_argv = list(sys.argv[1:] if argv is None else argv)
    if raw_argv[:1] == ["help"]:
        parser(prog).print_help()
        return 0

    parser_instance = parser(prog)
    args = parser_instance.parse_args(raw_argv)
    if args.command == "self-check":
        return _self_check(args.json)
    try:
        config = load_role_environment("worker", args.config)
        if args.command == "db":
            return _run_database(args)
        if args.command in {"setup", "pause", "resume"}:
            return _run_control(args.command, args, config)
        if args.command == "sandbox":
            return _exec_or_fail(sandbox_executable_path(), list(args.args))
        if args.command == "test":
            return _exec_or_fail(ACCEPTANCE, list(args.args))
        parser_instance.error(f"未知命令: {args.command}")
    except KeyboardInterrupt:
        if args.command == "pause":
            print(
                "neubox node: 等待已中断；Worker 保持暂停。"
                "资源释放后请重新执行 neubox node pause。",
                file=sys.stderr,
            )
        else:
            print("neubox node: 操作已中断。", file=sys.stderr)
        return 130
    except (RuntimeError, OSError, ValueError, subprocess.SubprocessError) as exc:
        print(f"neubox node: {exc}", file=sys.stderr)
        return 1
    return 2


if __name__ == "__main__":
    raise SystemExit(main())
