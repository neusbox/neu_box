#!/usr/bin/env python3
"""Compose one Neu Box RPM from prebuilt Worker, client, and runtime artifacts."""

from __future__ import annotations

import argparse
import gzip
import json
import os
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path


ROOT = Path(__file__).resolve().parents[2]
RPM_DIR = Path(__file__).resolve().parent
DEFAULT_BUILD = ROOT / "build" / "release"

# RPM 的 Version/Release 必须路径安全且不含 '-'（版本分隔符）。
_RELEASE_PATTERN = re.compile(r"[A-Za-z0-9][A-Za-z0-9._+~]*")


def _api_version() -> int:
    """读 Worker 包声明的 HTTP API 版本（真实兼容性依据之一）。"""
    text = (ROOT / "src" / "neu_box" / "__init__.py").read_text(
        encoding="utf-8"
    )
    match = re.search(r"^API_VERSION\s*=\s*(\d+)", text, re.M)
    if not match:
        raise SystemExit("cannot read API_VERSION from src/neu_box/__init__.py")
    return int(match.group(1))


def _project_version() -> str:
    text = (ROOT / "src" / "neu_box" / "__init__.py").read_text(
        encoding="utf-8"
    )
    match = re.search(r'^__version__\s*=\s*["\']([^"\']+)["\']', text, re.M)
    if not match:
        raise SystemExit("cannot read __version__ from src/neu_box/__init__.py")
    return match.group(1)


def _validate_bundle_symlink(root: Path, path: Path, target: str) -> Path:
    if Path(target).is_absolute():
        raise SystemExit(f"Worker bundle contains an absolute symlink: {path}")
    try:
        resolved = (path.parent / target).resolve(strict=True)
        resolved.relative_to(root.resolve())
    except (FileNotFoundError, RuntimeError, ValueError) as exc:
        raise SystemExit(
            f"Worker bundle symlink is broken or escapes the bundle: "
            f"{path} -> {target}"
        ) from exc
    return resolved


def _path(value: str) -> Path:
    return Path(value).expanduser().resolve()


def _require_file(path: Path, description: str, *, executable: bool = False) -> None:
    if not path.is_file():
        raise SystemExit(f"missing {description}: {path}")
    if executable and not os.access(path, os.X_OK):
        raise SystemExit(f"{description} is not executable: {path}")


def _require_dir(path: Path, description: str) -> None:
    if not path.is_dir():
        raise SystemExit(f"missing {description}: {path}")


def _copy_file(source: Path, destination: Path, mode: int) -> None:
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(source, destination)
    destination.chmod(mode)


def _copy_tree(source: Path, destination: Path) -> None:
    destination.parent.mkdir(parents=True, exist_ok=True)
    shutil.copytree(source, destination, symlinks=True)


def _publish_file(source: Path, destination: Path) -> None:
    """Atomically publish a release file, replacing the same output name."""
    if destination.is_symlink() or (
        destination.exists() and not destination.is_file()
    ):
        raise SystemExit(
            f"release output target is not a regular file: {destination}"
        )

    destination.parent.mkdir(parents=True, exist_ok=True)
    descriptor, temporary_name = tempfile.mkstemp(
        prefix=f".{destination.name}.",
        suffix=".tmp",
        dir=destination.parent,
    )
    os.close(descriptor)
    temporary = Path(temporary_name)
    try:
        shutil.copy2(source, temporary)
        os.replace(temporary, destination)
    finally:
        temporary.unlink(missing_ok=True)
    print(destination)


def _publish_latest(source: Path, alias: Path) -> None:
    """发布/刷新稳定别名副本；内容与带构建号的产物完全一致。"""
    if alias.is_symlink():
        # 允许把上次的软链直接换成普通文件副本，保证 update 拿到的是一份
        # 自洽的包（不会因为符号链接指向被清掉的旧构建而失效）。
        alias.unlink()
    _publish_file(source, alias)


def _run(command: list[str]) -> None:
    print("+", " ".join(command), flush=True)
    subprocess.run(command, check=True)


def _capture(command: list[str], description: str, *, timeout: int = 15) -> str:
    try:
        result = subprocess.run(
            command,
            check=True,
            text=True,
            capture_output=True,
            env={**os.environ, "LC_ALL": "C"},
            timeout=timeout,
        )
    except FileNotFoundError as exc:
        raise SystemExit(f"missing build command: {command[0]}") from exc
    except subprocess.TimeoutExpired as exc:
        raise SystemExit(f"timed out while {description}") from exc
    except subprocess.CalledProcessError as exc:
        detail = (exc.stderr or exc.stdout or "").strip()
        suffix = f": {detail}" if detail else ""
        raise SystemExit(f"failed while {description}{suffix}") from exc
    return result.stdout


def _elf_headers(path: Path, description: str) -> dict[str, str]:
    output = _capture(
        ["readelf", "--file-header", str(path)],
        f"reading {description} ELF header: {path}",
    )
    return dict(
        re.findall(
            r"^\s*(Class|Data|Type|Machine):\s*(.*?)\s*$",
            output,
            flags=re.MULTILINE,
        )
    )


def _expected_elf_machine() -> str:
    return {
        "aarch64": "AArch64",
        "x86_64": "Advanced Micro Devices X86-64",
    }[platform.machine()]


def _validate_native_sandbox(path: Path) -> None:
    headers = _elf_headers(path, "native sandbox")
    expected = {
        "Class": "ELF64",
        "Data": "2's complement, little endian",
        "Machine": _expected_elf_machine(),
    }
    for field, value in expected.items():
        if headers.get(field) != value:
            raise SystemExit(
                f"native sandbox has unexpected {field}: "
                f"{headers.get(field)!r} (expected {value!r})"
            )
    if not headers.get("Type", "").startswith(("EXEC ", "DYN ")):
        raise SystemExit(
            "native sandbox is not an executable ELF: "
            f"{headers.get('Type')!r}"
        )

    help_output = _capture(
        [str(path), "--help"],
        f"executing native sandbox self-check: {path}",
    )
    required_help = (
        "--bpf-object PATH",
        "create <name> <cpu> <mem>",
        "join <name> <PID>",
        "cleanup",
    )
    if any(marker not in help_output for marker in required_help):
        raise SystemExit(
            "native sandbox --help output does not identify the expected CLI"
        )


def _is_elf(path: Path) -> bool:
    try:
        with path.open("rb") as stream:
            return stream.read(4) == b"\x7fELF"
    except OSError as exc:
        raise SystemExit(f"cannot read Worker bundle file: {path}: {exc}") from exc


def _validate_worker_elf_architecture(
    worker_bundle: Path,
    worker: Path,
) -> None:
    _validate_elf_bundle(worker_bundle, worker, "Worker")


def _validate_elf_bundle(bundle: Path, entry: Path, description: str) -> None:
    """自检 PyInstaller onedir 产物：入口是 ELF、架构对、软链不出目录。"""
    if bundle.is_symlink():
        raise SystemExit(
            f"PyInstaller {description} bundle must not be a symlink: {bundle}"
        )
    bundle_root = bundle.resolve()
    if entry.is_symlink():
        _validate_bundle_symlink(bundle_root, entry, os.readlink(entry))
    if not _is_elf(entry):
        raise SystemExit(
            f"PyInstaller {description} entry point is not an ELF executable: "
            f"{entry}"
        )

    expected = {
        "Class": "ELF64",
        "Data": "2's complement, little endian",
        "Machine": _expected_elf_machine(),
    }
    for current, directory_names, file_names in os.walk(
        bundle,
        topdown=True,
        followlinks=False,
    ):
        directory_names.sort()
        for directory_name in directory_names:
            directory = Path(current) / directory_name
            if directory.is_symlink():
                _validate_bundle_symlink(
                    bundle_root,
                    directory,
                    os.readlink(directory),
                )
        for file_name in sorted(file_names):
            path = Path(current) / file_name
            if path.is_symlink():
                _validate_bundle_symlink(
                    bundle_root,
                    path,
                    os.readlink(path),
                )
                continue
            if not path.is_file() or not _is_elf(path):
                continue
            relative = path.relative_to(bundle)
            headers = _elf_headers(path, f"{description} bundle file {relative}")
            if headers.get("Machine") == "Linux BPF":
                continue
            for field, expected_value in expected.items():
                if headers.get(field) != expected_value:
                    raise SystemExit(
                        f"{description} bundle ELF {relative} has unexpected "
                        f"{field}: {headers.get(field)!r} "
                        f"(expected {expected_value!r})"
                    )


def _validate_deployment_tests(bundle: Path) -> None:
    """验收套件产物：能起来、pytest 在包里、套件源码齐全。"""
    entry = bundle / "neu-box-deployment-tests"
    _require_file(
        entry, "deployment acceptance suite entry point", executable=True,
    )
    _validate_elf_bundle(bundle, entry, "deployment tests")
    observed = _capture(
        [str(entry), "--self-check"],
        f"running deployment acceptance suite self-check: {entry}",
        timeout=60,
    )
    for marker in ("pytest ", "suite: "):
        if marker not in observed:
            raise SystemExit(
                f"deployment acceptance suite self-check output is not "
                f"recognizable (missing {marker!r}): {observed.strip()[:400]}"
            )


# 业务版本字符串只用于展示与排错，不是兼容性依据：RPM Version、Worker
# __version__、客户端展示值可以不同，构建不因它们不一致而拒绝。真正的检查是
# 角色/API/schema、架构、原生 ABI、能力与二进制存在性。
def _read_component_version(binary: Path, description: str) -> str:
    """读组件自报的展示版本；读不到也不阻止构建。"""
    try:
        return _capture(
            [str(binary), "--version"],
            f"reading {description} version: {binary}",
        ).strip()
    except SystemExit:
        return "unknown"


def _probe_worker(worker: Path, expected_api: int) -> dict:
    """探测**实际待打包的** Worker，而不是只相信退出码。

    只读自检（`__node_maintenance__ self-check --json`）证明这个可执行文件确实
    是能维护本机的 Worker：角色是 worker、API 版本够、维护模式在。业务版本
    字符串可以不同，但角色/API/能力不对就是打包错误 —— 一个同架构的
    /bin/true 也能以 0 退出，所以必须校验内容。
    """
    raw = _capture(
        [str(worker), "__node_maintenance__", "self-check", "--json"],
        f"probing the packaged Worker: {worker}",
        timeout=120,
    )
    try:
        payload = json.loads(raw)
    except ValueError as exc:
        raise SystemExit(
            f"packaged Worker self-check did not return JSON ({worker}): "
            f"{raw.strip()[:300]!r}"
        ) from exc
    if not isinstance(payload, dict):
        raise SystemExit(
            f"packaged Worker self-check returned {type(payload).__name__}, "
            "expected an object"
        )
    if payload.get("role") != "worker":
        raise SystemExit(
            f"packaged Worker reports role={payload.get('role')!r}, expected "
            f"'worker' ({worker})"
        )
    observed_api = payload.get("api_version")
    if not isinstance(observed_api, int) or observed_api < expected_api:
        raise SystemExit(
            f"packaged Worker reports api_version={observed_api!r}, but the RP"
            f"M ships API {expected_api}; the bundle is stale ({worker})"
        )
    capabilities = payload.get("capabilities") or []
    if "node-local-maintenance" not in capabilities:
        raise SystemExit(
            "packaged Worker does not advertise node-local-maintenance; "
            f"`neubox node ...` would have no maintenance mode ({worker})"
        )
    if payload.get("maintenance_mode") != "embedded":
        raise SystemExit(
            f"packaged Worker maintenance_mode={payload.get('maintenance_mode')!r}, "
            f"expected 'embedded' ({worker})"
        )
    # 必须是真正的整数：缺失、字符串或 bool 都不能当作"兼容性可选项"放过。
    schema_version = payload.get("schema_version")
    if not isinstance(schema_version, int) or isinstance(schema_version, bool):
        raise SystemExit(
            "packaged Worker must report an integer schema_version, got "
            f"{schema_version!r} ({worker})"
        )
    if schema_version <= 0:
        raise SystemExit(
            f"packaged Worker reports schema_version={schema_version} ({worker})"
        )
    return payload


def _record_component_version(observed: str, expected: str, description: str) -> None:
    """中性记录展示版本差异。

    解耦之后"组件自报版本 != RPM Version"是正常状态，不是问题：只把实际值写进
    manifest 供排错，不打印 warning、不要求任何处理。
    """
    if observed:
        print(
            f"info: {description} 展示版本 {observed}（RPM Version {expected}；"
            "仅展示，不参与兼容性判断）",
            flush=True,
        )


def _validate_bpf_object(path: Path) -> None:
    observed_headers = _elf_headers(path, "BPF")
    expected_headers = {
        "Class": "ELF64",
        "Data": "2's complement, little endian",
        "Type": "REL (Relocatable file)",
        "Machine": "Linux BPF",
    }
    for field, expected in expected_headers.items():
        if observed_headers.get(field) != expected:
            raise SystemExit(
                f"BPF object has unexpected {field}: "
                f"{observed_headers.get(field)!r} (expected {expected!r})"
            )

    section_output = _capture(
        ["readelf", "--sections", "--wide", str(path)],
        f"reading BPF ELF sections: {path}",
    )
    sections = set(
        re.findall(r"^\s*\[\s*\d+\]\s+(\S+)", section_output, re.MULTILINE)
    )
    required_sections = {"cgroup/dev", ".maps", ".rodata", "license"}
    missing_sections = sorted(required_sections - sections)
    if missing_sections:
        raise SystemExit(
            "BPF object is missing required sections: "
            + ", ".join(missing_sections)
        )

    symbol_output = _capture(
        ["readelf", "--symbols", "--wide", str(path)],
        f"reading BPF ELF symbols: {path}",
    )
    global_symbols = set(
        re.findall(
            r"^\s*\d+:\s+\S+\s+\d+\s+\S+\s+GLOBAL\s+\S+\s+\S+\s+(\S+)\s*$",
            symbol_output,
            flags=re.MULTILINE,
        )
    )
    required_symbols = {
        # 程序 + 三个 map + license。devdrv_major / host_mnt_ns 是
        # struct bpf_config 的成员，不是全局符号，不能列在这里。
        "device_reserve",
        "reserved_devices",
        "reserved_majors",
        "container_owner",
        "LICENSE",
    }
    missing_symbols = sorted(required_symbols - global_symbols)
    if missing_symbols:
        raise SystemExit(
            "BPF object is missing required global symbols: "
            + ", ".join(missing_symbols)
        )


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", default=_project_version())
    parser.add_argument(
        "--release",
        default=None,
        help=(
            "RPM release 标识；默认自动生成一个 UTC 构建标识。构建入口 "
            "build_release.py 会生成一次并把同一个值传进来"
        ),
    )
    parser.add_argument(
        "--worker-bundle",
        type=_path,
        default=DEFAULT_BUILD / "pyinstaller-dist" / "neuboxd",
        help="prebuilt PyInstaller onedir bundle",
    )
    parser.add_argument(
        "--sandbox-executable",
        type=_path,
        default=DEFAULT_BUILD / "native-sandbox" / "neu-box-sandbox",
    )
    parser.add_argument(
        "--bpf-object",
        type=_path,
        default=DEFAULT_BUILD / "native-sandbox" / "device_block.o",
    )
    parser.add_argument(
        "--client-executable",
        type=_path,
        default=DEFAULT_BUILD / "client" / "neubox",
        help="prebuilt Go client from native/client",
    )
    parser.add_argument(
        "--runtime-bin-dir",
        type=_path,
        default=DEFAULT_BUILD / "runtime",
        help="prebuilt Go OCI runtime and hook binaries",
    )
    parser.add_argument(
        "--info-dir",
        type=_path,
        default=ROOT / "src" / "neu_box" / "resources" / "info",
    )
    parser.add_argument(
        "--config",
        type=_path,
        default=ROOT / "deploy" / "config" / "worker.env.example",
    )
    parser.add_argument(
        "--unit",
        type=_path,
        default=ROOT / "deploy" / "systemd" / "neuboxd.service",
    )
    parser.add_argument(
        "--tests-bundle",
        type=_path,
        default=DEFAULT_BUILD / "pyinstaller-dist" / "neu-box-deployment-tests",
        help="prebuilt PyInstaller onedir bundle of the deployment suite",
    )
    parser.add_argument(
        "--output-dir",
        type=_path,
        default=ROOT / "dist" / "rpm",
    )
    parser.add_argument(
        "--source-only",
        action="store_true",
        help="only emit the rpmbuild source tarball and rendered spec",
    )
    parser.set_defaults(latest_alias=True)
    parser.add_argument(
        "--no-latest-alias",
        dest="latest_alias",
        action="store_false",
        help=(
            "do not publish the stable neuboxd-latest.<arch>.rpm copy next to "
            "the versioned RPM (default: publish it, so `neubox node update` "
            "has one fixed path)"
        ),
    )
    parser.add_argument(
        "--allow-external-inputs",
        action="store_true",
        help=(
            "allow non-repository info/config/unit inputs (explicit switch; "
            "not inferred from the version or release string)"
        ),
    )
    return parser


def _validate_args(args: argparse.Namespace) -> None:
    if not _RELEASE_PATTERN.fullmatch(args.version):
        raise SystemExit("RPM version must be path-safe and must not contain '-'")
    if not _RELEASE_PATTERN.fullmatch(args.release):
        raise SystemExit("RPM release must be path-safe and must not contain '-'")
    if platform.machine() not in {"x86_64", "aarch64"}:
        raise SystemExit(f"unsupported build architecture: {platform.machine()}")

    repository_inputs = {
        "device info script directory": (
            args.info_dir,
            ROOT / "src" / "neu_box" / "resources" / "info",
        ),
        "Worker configuration": (
            args.config,
            ROOT / "deploy" / "config" / "worker.env.example",
        ),
        "systemd unit": (
            args.unit,
            ROOT / "deploy" / "systemd" / "neuboxd.service",
        ),
    }
    external_inputs = [
        description
        for description, (observed, expected) in repository_inputs.items()
        if observed.resolve() != expected.resolve()
    ]
    if external_inputs and not getattr(args, "allow_external_inputs", False):
        raise SystemExit(
            "production packaging requires repository-owned inputs; "
            "external inputs require the explicit --allow-external-inputs switch: "
            + ", ".join(external_inputs)
        )

    _require_dir(args.worker_bundle, "PyInstaller worker bundle")
    worker = args.worker_bundle / "neuboxd"
    _require_file(
        worker,
        "PyInstaller worker entry point",
        executable=True,
    )
    _validate_worker_elf_architecture(
        args.worker_bundle,
        worker,
    )
    worker_version = _read_component_version(worker, "PyInstaller Worker")
    _record_component_version(worker_version, args.version, "PyInstaller Worker")
    args.worker_version = worker_version
    # 真实探针结果留到 manifest 里，与迁移文件算出的 schema 一起交叉校验。
    args.worker_probe = _probe_worker(worker, _api_version())
    _require_file(args.sandbox_executable, "native sandbox", executable=True)
    _validate_native_sandbox(args.sandbox_executable)
    _require_file(args.bpf_object, "precompiled BPF object")
    if args.sandbox_executable.parent != args.bpf_object.parent:
        raise SystemExit(
            "native sandbox and device_block.o must come from the same build "
            "directory"
        )
    _validate_bpf_object(args.bpf_object)
    _require_file(args.client_executable, "Go client", executable=True)
    client_headers = _elf_headers(args.client_executable, "Go client")
    if client_headers.get("Machine") != _expected_elf_machine():
        raise SystemExit("Go client architecture does not match the RPM")
    client_version_json = _capture(
        [str(args.client_executable), "--json", "version"],
        "checking Go client version",
    )
    try:
        client_version = json.loads(client_version_json)["version"]
    except (ValueError, KeyError, TypeError) as exc:
        raise SystemExit(
            f"Go client did not return a JSON version: {client_version_json!r}"
        ) from exc
    _record_component_version(
        str(client_version), args.version, "Go client",
    )
    args.client_version = str(client_version)
    _require_dir(args.runtime_bin_dir, "OCI runtime binary directory")
    for name in ("neu-box-runtime", "neu-box-hook"):
        binary = args.runtime_bin_dir / name
        _require_file(binary, name, executable=True)
        headers = _elf_headers(binary, name)
        if headers.get("Machine") != _expected_elf_machine():
            raise SystemExit(f"{name} architecture does not match the RPM")
    _require_dir(args.info_dir, "device info script directory")
    info_scripts = list(args.info_dir.glob("*_info.sh"))
    if not info_scripts:
        raise SystemExit(f"no *_info.sh scripts found in {args.info_dir}")
    _require_file(args.config, "Worker configuration")
    _require_file(args.unit, "systemd unit")
    _require_file(
        ROOT / "deploy" / "config" / "runtime.env.example",
        "runtime configuration example",
    )
    _require_dir(args.tests_bundle, "deployment acceptance suite bundle")
    _validate_deployment_tests(args.tests_bundle)
    _require_file(ROOT / "LICENSE", "license")
    _require_file(RPM_DIR / "neuboxd.spec", "RPM spec")

    if not external_inputs:
        repository_paths = [
            args.info_dir,
            args.config,
            args.unit,
        ]
        repository_paths.extend(info_scripts)
        symlinks = [path for path in repository_paths if path.is_symlink()]
        if symlinks:
            raise SystemExit(
                "repository-owned packaging inputs must not be symlinks: "
                + ", ".join(str(path) for path in symlinks)
            )


def _compose_source(args: argparse.Namespace, topdir: Path) -> tuple[Path, Path]:
    api_version = _api_version()
    name = f"neuboxd-{args.version}"
    source_root = topdir / "source" / name
    rootfs = source_root / "rootfs"

    _copy_tree(
        args.worker_bundle,
        rootfs / "usr" / "libexec" / "neu-box" / "neuboxd",
    )
    _copy_file(
        args.sandbox_executable,
        rootfs / "usr" / "libexec" / "neu-box" / "neu-box-sandbox",
        0o755,
    )
    _copy_file(
        args.bpf_object,
        rootfs / "usr" / "libexec" / "neu-box" / "device_block.o",
        0o644,
    )
    client = rootfs / "usr" / "local" / "bin" / "neubox"
    _copy_file(args.client_executable, client, 0o755)
    for runtime_name in ("neu-box-runtime", "neu-box-hook"):
        _copy_file(
            args.runtime_bin_dir / runtime_name,
            rootfs / "usr" / "libexec" / "neu-box" / runtime_name,
            0o755,
        )
    _copy_file(
        ROOT / "deploy" / "config" / "runtime.env.example",
        rootfs / "usr" / "share" / "neu-box" / "runtime.env.example",
        0o644,
    )
    _copy_tree(args.info_dir, rootfs / "usr" / "share" / "neu-box" / "info")
    for script in (rootfs / "usr" / "share" / "neu-box" / "info").glob(
        "*_info.sh"
    ):
        script.chmod(0o755)
    # 实机验收套件是 PyInstaller onedir 产物（自带 pytest 与套件源码），
    # 部署机上不需要 Python 环境。
    _copy_tree(
        args.tests_bundle,
        rootfs / "usr" / "libexec" / "neu-box" / "tests",
    )
    tests_entry = (
        rootfs / "usr" / "libexec" / "neu-box" / "tests"
        / "neu-box-deployment-tests"
    )
    if tests_entry.is_file():
        tests_entry.chmod(0o755)
    _copy_file(
        args.unit,
        rootfs / "usr" / "lib" / "systemd" / "system" / "neuboxd.service",
        0o644,
    )
    _copy_file(args.config, rootfs / "etc" / "neu-box" / "worker.env", 0o640)
    migration_files = sorted(
        path.name for path in (ROOT / "src" / "neu_box" /
                               "migrations").iterdir()
        if re.fullmatch(r"[0-9]{4}_[a-z0-9_]+\.(?:sql|py)", path.name)
    )
    probe = getattr(args, "worker_probe", {}) or {}
    worker_version = getattr(args, "worker_version", "") or "unknown"
    client_version = getattr(args, "client_version", "") or "unknown"
    packaged_schema = max(
        (int(name[:4]) for name in migration_files), default=0,
    )
    probed_schema = probe.get("schema_version")
    if probed_schema != packaged_schema:
        raise SystemExit(
            "packaged Worker reports schema_version="
            f"{probed_schema!r} but this RPM ships migrations up to "
            f"{packaged_schema}; rebuild the Worker bundle from the current source"
        )

    manifest = {
        "component": "neuboxd",
        "bundled_components": ["worker", "client", "runtime"],
        # version/release 是排错用的展示信息；兼容性只看 api_version、
        # schema_version、compatibility 里列出的真实能力与 ABI。
        "version": args.version,
        "worker_version": worker_version,
        "client_version": client_version,
        "release": args.release,
        "api_version": api_version,
        "schema_version": packaged_schema,
        "migrations": migration_files,
        "compatibility": {
            "api_version": api_version,
            "schema_version": packaged_schema,
            "architecture": platform.machine(),
            "capabilities": [
                "tasks-v2",
                "sandbox-v2",
                "containers-v2",
                "node-local-maintenance",
            ],
            "runtime_abi": {"oci_runtime_spec": "1.0",
                            "hook_phase": "createRuntime"},
        },
        "entrypoints": {
            "client": "/usr/local/bin/neubox",
            "daemon": "/usr/libexec/neu-box/neuboxd/neuboxd",
            "node_maintenance": "__node_maintenance__",
        },
        "upgrade": "node-update",
    }
    manifest_path = rootfs / "usr" / "share" / "neu-box" / "manifest.json"
    manifest_path.parent.mkdir(parents=True, exist_ok=True)
    manifest_path.write_text(
        json.dumps(manifest, ensure_ascii=False, indent=2) + "\n",
        encoding="utf-8",
    )
    (rootfs / "var" / "lib" / "neu-box" / "worker").mkdir(parents=True)
    _copy_file(ROOT / "LICENSE", source_root / "LICENSE", 0o644)
    _copy_file(ROOT / "docs" / "deployment.md", source_root / "DEPLOYMENT.md", 0o644)

    sources = topdir / "SOURCES"
    specs = topdir / "SPECS"
    sources.mkdir(parents=True)
    specs.mkdir(parents=True)
    archive = sources / f"{name}-{args.release}.tar.gz"
    with archive.open("wb") as raw_archive:
        with gzip.GzipFile(
            filename="",
            mode="wb",
            fileobj=raw_archive,
            mtime=0,
        ) as compressed_archive:
            with tarfile.open(
                fileobj=compressed_archive,
                mode="w",
                format=tarfile.PAX_FORMAT,
            ) as tar:
                def normalize(member: tarfile.TarInfo) -> tarfile.TarInfo:
                    member.uid = 0
                    member.gid = 0
                    member.uname = "root"
                    member.gname = "root"
                    member.mtime = 0
                    member.pax_headers = {}
                    return member

                tar.add(source_root, arcname=name, filter=normalize)
    spec = specs / "neuboxd.spec"
    spec_template = (RPM_DIR / "neuboxd.spec").read_text(
        encoding="utf-8"
    )
    spec.write_text(
        spec_template.replace(
            "%{!?neu_box_version:%global neu_box_version 0.0.0}",
            f"%global neu_box_version {args.version}",
            1,
        ).replace(
            "%{!?neu_box_release:%global neu_box_release 1}",
            f"%global neu_box_release {args.release}",
            1,
        ),
        encoding="utf-8",
    )
    return archive, spec


def main() -> int:
    parser = _parser()
    args = parser.parse_args()
    if not args.release:
        # 直接调用本脚本时也要有默认构建标识，和 build_release.py 行为一致。
        sys.path.insert(0, str(ROOT / "deploy"))
        from buildinfo import generate_build_id

        args.release = generate_build_id()
    _validate_args(args)
    args.output_dir.mkdir(parents=True, exist_ok=True)

    with tempfile.TemporaryDirectory(prefix="neu-box-rpmbuild-") as raw_temp:
        topdir = Path(raw_temp)
        for directory in ("BUILD", "BUILDROOT", "RPMS", "SRPMS", "TMP"):
            (topdir / directory).mkdir()
        archive, spec = _compose_source(args, topdir)

        if args.source_only:
            output_archive = args.output_dir / archive.name
            output_spec = args.output_dir / (
                f"neuboxd-{args.version}-{args.release}.spec"
            )
            _publish_file(archive, output_archive)
            _publish_file(spec, output_spec)
            return 0

        command = [
            "rpmbuild",
            "-bb",
            "--define",
            f"_topdir {topdir}",
            "--define",
            f"_tmppath {topdir / 'TMP'}",
            "--define",
            f"neu_box_version {args.version}",
            "--define",
            f"neu_box_release {args.release}",
        ]
        command.append(str(spec))
        _run(command)

        packages = sorted((topdir / "RPMS").glob("**/*.rpm"))
        if not packages:
            raise SystemExit("rpmbuild completed without producing an RPM")
        for package in packages:
            destination = args.output_dir / package.name
            _publish_file(package, destination)
            if args.latest_alias:
                # 稳定别名：`neubox node update` 有一条固定命令，不用手抄构建
                # 号，也不会让 shell 通配符展开成多个参数。真实带构建号的产物
                # 仍然保留，用于排错和复现。
                alias = args.output_dir / f"neuboxd-latest.{platform.machine()}.rpm"
                _publish_latest(destination, alias)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
