"""构建与打包契约：版本解耦、默认构建标识、维护模式只走一个程序。

这些是纯单元测试：不调用 rpmbuild、dnf、PyInstaller 或 systemctl，只校验源码
里的契约（参数默认值、清单内容、spec 的安装/提示、供应脚本里的自检）。
"""

from __future__ import annotations

import importlib.util
import json
import re
from datetime import datetime, timezone
from pathlib import Path

import pytest

from neu_box import API_VERSION


ROOT = Path(__file__).resolve().parents[2]
DEPLOY = ROOT / "deploy"


def _load(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module


buildinfo = _load("neu_box_buildinfo", DEPLOY / "buildinfo.py")
build_release = _load("neu_box_build_release", DEPLOY / "build_release.py")
build_rpm = _load("neu_box_build_rpm", DEPLOY / "rpm" / "build_rpm.py")


# ── 默认构建标识 ────────────────────────────────────────────────


def test_generated_build_id_is_utc_stamped_and_rpm_safe():
    moment = datetime(2025, 3, 4, 5, 6, 7, tzinfo=timezone.utc)
    identifier = buildinfo.generate_build_id(moment)
    assert identifier.startswith("20250304T050607Z.")
    assert build_rpm._RELEASE_PATTERN.fullmatch(identifier), identifier
    assert "-" not in identifier
    # 后缀足够长，避免同秒内的随机碰撞。
    suffix = identifier.split(".", 1)[1]
    assert len(suffix) == 8 and all(c in "0123456789abcdef" for c in suffix), suffix


def test_generated_build_ids_do_not_collide_within_the_same_second():
    moment = datetime(2025, 3, 4, 5, 6, 7, tzinfo=timezone.utc)
    identifiers = {buildinfo.generate_build_id(moment) for _ in range(64)}
    # 时间戳相同，靠 32 bit 随机后缀区分。碰撞概率约 64²/2³³ ≈ 5e-7，用例
    # 不会因为随机空间太小而间歇失败。
    assert len(identifiers) == 64


def test_explicit_release_is_kept_for_reproduction():
    assert buildinfo.resolve_release("42") == "42"
    assert buildinfo.resolve_release("0.6.0.dev1").startswith("0.6.0.dev1")


def test_default_release_is_generated_not_fixed():
    assert buildinfo.resolve_release(None) != "1"
    assert buildinfo.resolve_release(None) != buildinfo.resolve_release(None)


def test_both_build_entry_points_default_to_generated_release():
    """两个入口的 --release 默认都必须留空，由同一个生成器补上。"""
    source = (DEPLOY / "build_release.py").read_text(encoding="utf-8")
    assert 'default=None' in source
    assert "resolve_release(" in source
    assert '"--release", args.release' not in source
    assert '"--release", release' in source

    rpm_source = (DEPLOY / "rpm" / "build_rpm.py").read_text(encoding="utf-8")
    assert "generate_build_id()" in rpm_source


# ── 取消版本绑定 ────────────────────────────────────────────────


def _asserts_together(source: str) -> None:
    for pattern in (
        r"worker.*version.*does not match",
        r"does not match RPM\s*Version",
        r"version != args\.version",
    ):
        assert re.search(pattern, source, re.IGNORECASE) is None, pattern


def test_build_rpm_does_not_bind_component_versions_to_rpm_version():
    source = (DEPLOY / "rpm" / "build_rpm.py").read_text(encoding="utf-8")
    _asserts_together(source)
    assert "_probe_worker(" in source, "必须探测真实的待打包 Worker"


def test_version_comparison_is_not_a_release_gate_in_rpm_spec():
    spec = (DEPLOY / "rpm" / "neuboxd.spec").read_text(encoding="utf-8")
    # 包格式要求的 Version/Release 仍然存在。
    assert "Version:        %{neu_box_version}" in spec
    assert "Release:        %{neu_box_release}" in spec
    # 但不再有 .dev 之类的后缀门槛。
    assert ".dev" not in spec


def test_external_inputs_gate_is_an_explicit_switch():
    source = (DEPLOY / "rpm" / "build_rpm.py").read_text(encoding="utf-8")
    assert 'args.release.endswith(".dev")' not in source
    assert "--allow-external-inputs" in source


def test_worker_probe_checks_role_api_and_maintenance_mode():
    source = (DEPLOY / "rpm" / "build_rpm.py").read_text(encoding="utf-8")
    probe = source[source.index("def _probe_worker"):source.index("def _record_component_version")]
    for marker in (
        "self-check",
        '"role"',
        "api_version",
        "node-local-maintenance",
        "maintenance_mode",
        "schema_version",
    ):
        assert marker in probe, marker
    # 只看退出码会把 /bin/true 之类当成 Worker。
    assert "returncode" not in probe


def test_no_neuboxctl_packaging_left():
    for path in (
        DEPLOY / "build_release.py",
        DEPLOY / "rpm" / "build_rpm.py",
        DEPLOY / "rpm" / "neuboxd.spec",
        ROOT / "pyproject.toml",
    ):
        source = path.read_text(encoding="utf-8")
        assert "neuboxctl.spec" not in source, path
        assert "neuboxctl = " not in source, path
        assert "--ctl-bundle" not in source, path
    assert not (DEPLOY / "pyinstaller" / "neuboxctl.spec").exists()


def test_rpm_spec_rejects_a_shipped_neuboxctl():
    spec = (DEPLOY / "rpm" / "neuboxd.spec").read_text(encoding="utf-8")
    assert "test ! -e %{buildroot}/usr/local/bin/neuboxctl" in spec
    assert "test ! -e %{buildroot}%{_libexecdir}/neu-box/bin" in spec
    assert "test ! -e %{buildroot}%{_libexecdir}/neu-box/ctl" in spec
    assert "test ! -e %{buildroot}%{_libexecdir}/neu-box/neuboxctl" in spec
    # 文件清单里也不能再列 ctl bundle 或私有软链。
    files = spec[spec.index("%files"):]
    assert "neu-box/ctl" not in files
    assert "neu-box/bin" not in files


def test_rpm_spec_user_hints_use_neubox_node():
    spec = (DEPLOY / "rpm" / "neuboxd.spec").read_text(encoding="utf-8")
    assert "sudo neubox node setup" in spec
    assert "sudo neubox node test" in spec
    assert "sudo neubox node pause" in spec
    assert "neubox node update" in spec
    assert "/usr/libexec/neu-box/bin/neuboxctl" not in spec


def test_rpm_pre_refuses_install_while_maintenance_child_runs():
    spec = (DEPLOY / "rpm" / "neuboxd.spec").read_text(encoding="utf-8")
    pre = spec[spec.index("%pre\n"):spec.index("%post")]
    # 替换 onedir 之前不能有 Python 维护子进程还在加载模块。
    assert "__node_maintenance__" in pre
    assert "pgrep" in pre
    assert "neubox node pause" in pre


def test_pyinstaller_spec_collects_the_hidden_maintenance_module():
    spec = (DEPLOY / "pyinstaller" / "neuboxd.spec").read_text(encoding="utf-8")
    assert '"neu_box.node_maintenance"' in spec
    assert "required_modules" in spec
    assert "a.pure" in spec


def test_daemon_has_no_public_management_subcommands():
    from neu_box import app

    parser = app._parser()
    assert parser.parse_args(["serve"]).command == "serve"
    for name in ("setup", "pause", "resume", "db", "sandbox", "test"):
        with pytest.raises(SystemExit):
            parser.parse_args([name])
    assert app.MAINTENANCE_TOKEN not in parser.format_help()


# ── 真实探针的回归 ──────────────────────────────────────────────


def _probe_with(monkeypatch, output: str):
    captured = {}

    def fake_capture(command, description, *, timeout=15):
        captured["command"] = command
        return output

    monkeypatch.setattr(build_rpm, "_capture", fake_capture)
    return captured


def test_probe_worker_accepts_a_different_business_version(monkeypatch, tmp_path):
    """/bin/true 之类的同架构可执行文件退出 0，但内容不是 Worker —— 必须拒绝。"""
    worker = tmp_path / "neuboxd"
    worker.write_text("#!/bin/sh\n", encoding="utf-8")
    _probe_with(monkeypatch, json.dumps({
        "role": "worker",
        "version": "9.9.9-not-the-rpm-version",
        "api_version": API_VERSION,
        "schema_version": 8,
        "maintenance_mode": "embedded",
        "capabilities": ["node-local-maintenance"],
    }))
    payload = build_rpm._probe_worker(worker, API_VERSION)
    assert payload["version"] == "9.9.9-not-the-rpm-version"


@pytest.mark.parametrize(
    "payload,message",
    [
        ({"role": "webui", "api_version": 2, "schema_version": 8,
          "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "role"),
        ({"role": "worker", "api_version": 1, "schema_version": 8,
          "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "api_version"),
        ({"role": "worker", "api_version": 2, "schema_version": 8,
          "maintenance_mode": "embedded", "capabilities": []}, "node-local-maintenance"),
        ({"role": "worker", "api_version": 2, "schema_version": 8,
          "maintenance_mode": "remote", "capabilities": ["node-local-maintenance"]},
         "maintenance_mode"),
        ({"role": "worker", "api_version": 2, "schema_version": 0,
          "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "schema_version"),
        ({"role": "worker", "api_version": 2, "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "integer schema_version"),
        ({"role": "worker", "api_version": 2, "schema_version": "8",
          "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "integer schema_version"),
        ({"role": "worker", "api_version": 2, "schema_version": True,
          "maintenance_mode": "embedded",
          "capabilities": ["node-local-maintenance"]}, "integer schema_version"),
    ],
)
def test_probe_worker_rejects_wrong_role_api_or_missing_maintenance(
    monkeypatch, tmp_path, payload, message,
):
    worker = tmp_path / "neuboxd"
    worker.write_text("#!/bin/sh\n", encoding="utf-8")
    _probe_with(monkeypatch, json.dumps(payload))
    with pytest.raises(SystemExit) as failure:
        build_rpm._probe_worker(worker, API_VERSION)
    assert message in str(failure.value)


def test_probe_worker_rejects_non_json_output(monkeypatch, tmp_path):
    worker = tmp_path / "neuboxd"
    worker.write_text("#!/bin/sh\n", encoding="utf-8")
    _probe_with(monkeypatch, "")
    with pytest.raises(SystemExit) as failure:
        build_rpm._probe_worker(worker, API_VERSION)
    assert "JSON" in str(failure.value)


def test_probe_invokes_the_hidden_maintenance_self_check(monkeypatch, tmp_path):
    worker = tmp_path / "neuboxd"
    worker.write_text("#!/bin/sh\n", encoding="utf-8")
    captured = _probe_with(monkeypatch, json.dumps({
        "role": "worker", "api_version": API_VERSION, "schema_version": 8,
        "maintenance_mode": "embedded",
        "capabilities": ["node-local-maintenance"],
    }))
    build_rpm._probe_worker(worker, API_VERSION)
    assert captured["command"][1:] == ["__node_maintenance__", "self-check", "--json"]


def test_latest_alias_is_a_stable_single_argument():
    """发布后有一个固定路径的包，`node update` 不必手抄构建号也不会被通配符展开。"""
    source = (DEPLOY / "rpm" / "build_rpm.py").read_text(encoding="utf-8")
    assert "neuboxd-latest." in source
    assert "_publish_latest(" in source
    # 带版本号的产物仍然保留，用于排错与复现。
    assert "args.output_dir / package.name" in source


def test_docs_do_not_use_a_glob_that_expands_to_many_packages():
    for path in list((ROOT / "docs").glob("*.md")) + [ROOT / "README.md"]:
        text = path.read_text(encoding="utf-8")
        assert "node update ./dist/rpm/*.rpm" not in text, path
        assert "node update dist/rpm/*.rpm" not in text, path
