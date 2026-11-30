"""本机维护模式：入口、只读自检与 daemon 命令面。

`neubox node ...` 只是转发；真正的实现在 Worker 包里，随 neuboxd 一起发布。
这些测试锁住三件事：维护模式不启动服务、自检是只读探针、daemon 的公开命令
面仍然只有 serve。
"""

from __future__ import annotations

import json
import subprocess

import pytest

from neu_box import API_VERSION, app, node_maintenance


def test_daemon_still_only_exposes_serve():
    parser = app._parser()
    assert parser.parse_args(["serve"]).command == "serve"
    for name in node_maintenance.ACTIONS:
        with pytest.raises(SystemExit):
            parser.parse_args([name])


def test_maintenance_parser_exposes_setup_but_never_serve():
    parser = node_maintenance.parser()
    assert parser.parse_args(["setup"]).command == "setup"
    assert parser.parse_args(["pause"]).command == "pause"
    assert parser.parse_args(["self-check"]).command == "self-check"
    with pytest.raises(SystemExit):
        parser.parse_args(["serve"])


def test_maintenance_actions_do_not_include_serve():
    assert "serve" not in node_maintenance.ACTIONS


def test_maintenance_token_dispatch_keeps_global_option_position():
    """`neuboxd --config CFG __node_maintenance__ setup` 要正确转发到维护模式。"""
    seen = {}

    def fake(argv=None):
        seen["argv"] = argv
        return 0

    import neu_box.node_maintenance as maintenance

    original = maintenance.main
    maintenance.main = fake
    try:
        # 通过 app.main 的转发分支进入，绕开真正的 argparse 分支。
        from neu_box import app as daemon

        code = daemon.main(["--config", "/tmp/worker.env", "__node_maintenance__", "setup", "--timeout", "5"])
    finally:
        maintenance.main = original
    assert code == 0
    assert seen["argv"] == ["--config", "/tmp/worker.env", "setup", "--timeout", "5"]


def test_self_check_never_touches_the_host_database(monkeypatch, capsys):
    """构建机与新旧模式判定不能依赖宿主 DB：探针不得查询 schema 状态。

    把 schema_status / database_path 都换成会炸的替身，自检必须照常成功。
    """
    from neu_box.migrations import engine

    def explode(*_args, **_kwargs):
        raise AssertionError("自检不应读取宿主数据库")

    monkeypatch.setattr(engine, "schema_status", explode)
    monkeypatch.setattr(node_maintenance, "database_path", explode)

    assert node_maintenance.main(["self-check", "--json"]) == 0
    payload = json.loads(capsys.readouterr().out)

    assert payload["component"] == "neuboxd"
    assert payload["role"] == "worker"
    assert payload["api_version"] == API_VERSION
    assert payload["maintenance_mode"] == "embedded"
    assert "node-local-maintenance" in payload["capabilities"]
    # schema 是包自带的迁移目标版本，不是 0 占位，也不来自宿主库。
    assert payload["schema_version"] >= 8
    assert "database_state" not in payload


def test_self_check_human_output_mentions_role_and_maintenance(capsys):
    assert node_maintenance.main(["self-check"]) == 0
    output = capsys.readouterr().out
    assert "role: worker" in output
    assert "maintenance: embedded" in output
    assert "capabilities:" in output


def test_pause_interrupt_returns_clean_message(monkeypatch, capsys):
    monkeypatch.setattr(node_maintenance, "load_role_environment", lambda *_args: object())

    def interrupt(*_args):
        raise KeyboardInterrupt

    monkeypatch.setattr(node_maintenance, "_run_control", interrupt)
    assert node_maintenance.main(["pause"]) == 130
    error = capsys.readouterr().err
    assert "Worker 保持暂停" in error
    assert "neubox node pause" in error
    assert "Traceback" not in error


def test_setup_deferring_docker_reports_incomplete_not_success(monkeypatch):
    """setup 返回 False（Docker 待重启）时必须给独立退出码，不能是 0。"""
    monkeypatch.setattr(node_maintenance, "load_role_environment", lambda *_args: object())
    monkeypatch.setattr(node_maintenance, "env_int", lambda *args: 59075)
    monkeypatch.setattr(node_maintenance, "setup", lambda *a, **k: False)

    assert node_maintenance.main(["setup"]) == node_maintenance.SETUP_INCOMPLETE
    assert node_maintenance.SETUP_INCOMPLETE != 0


def test_runtime_config_header_and_hints_point_at_neubox_node():
    from neu_box.maintenance import runtime_config

    header = runtime_config._HEADER
    assert "neubox node setup" in header
    assert "neuboxctl" not in header


def test_missing_sandbox_executable_is_reported_not_crashed(tmp_path, monkeypatch, capsys):
    monkeypatch.setattr(node_maintenance, "load_role_environment", lambda *_args: object())
    monkeypatch.setattr(
        node_maintenance, "sandbox_executable_path",
        lambda: tmp_path / "no-such-sandbox",
    )
    assert node_maintenance.main(["sandbox", "list"]) == 1
    assert "无法执行" in capsys.readouterr().err
