# -*- mode: python ; coding: utf-8 -*-

from pathlib import Path

from PyInstaller.utils.hooks import collect_data_files, collect_submodules


ROOT = Path(SPECPATH).resolve().parents[1]
SRC = ROOT / "src"
MIGRATIONS_PACKAGE = "neu_box.migrations"
# Migration discovery hashes the packaged source bytes before applying them.
# Keep Python migrations as resources and as importable hidden modules; SQL
# migrations only need the resource copy.
datas = collect_data_files(MIGRATIONS_PACKAGE, include_py_files=True)
migration_hiddenimports = collect_submodules(MIGRATIONS_PACKAGE)

# 本机维护模式（`neubox node ...` → `neuboxd __node_maintenance__ ...`）在
# app.py 里是惰性导入，静态分析看不到；漏收集的表现是装完后
# `neubox node setup` 直接 ModuleNotFoundError。这里显式列出整条链。
maintenance_hiddenimports = [
    "neu_box.node_maintenance",
    "neu_box.maintenance.pause",
    "neu_box.maintenance.setup",
    "neu_box.maintenance.docker_config",
    "neu_box.maintenance.markers",
    "neu_box.maintenance.paths",
    "neu_box.maintenance.runtime_config",
    "neu_box.maintenance.worker_config",
    "neu_box.migrations.cli",
    "neu_box.migrations.engine",
    "neu_box.execution.host",
    "neu_box.execution.docker",
    "neu_box.execution.target",
    "neu_box.scheduling.queue",
    "neu_box.api.tasks",
    "neu_box.api.sandboxes",
    "neu_box.api.status",
    "neu_box.api.maintenance",
    "neu_box.api.containers",
    "neu_box.runtime.sandbox",
    "neu_box.runtime.devices",
    "neu_box.runtime.reaper",
    "neu_box.runtime.cgroup",
    "neu_box.runtime.containers",
    "neu_box.runtime.container_intents",
    *migration_hiddenimports,
]

a = Analysis(
    [str(SRC / "neu_box" / "app.py")],
    pathex=[str(SRC)],
    binaries=[],
    datas=datas,
    hiddenimports=maintenance_hiddenimports,
    hookspath=[],
    hooksconfig={},
    runtime_hooks=[],
    excludes=["bcrypt"],
    noarchive=False,
    optimize=1,
)

# 打包期自检：维护模式入口必须在依赖图里。a.pure 是 (name, path, typecode)
# 三元组，所以按名字集合比较。
required_modules = {
    "neu_box.node_maintenance",
    "neu_box.maintenance.setup",
    "neu_box.maintenance.pause",
}
available_modules = {entry[0] for entry in a.pure}
missing = sorted(required_modules - available_modules)
if missing:
    raise SystemExit(
        "neuboxd bundle would omit the local maintenance mode: "
        + ", ".join(missing)
    )

pyz = PYZ(a.pure)

exe = EXE(
    pyz,
    a.scripts,
    [],
    exclude_binaries=True,
    name="neuboxd",
    debug=False,
    bootloader_ignore_signals=False,
    strip=False,
    upx=False,
    console=True,
)
coll = COLLECT(
    exe,
    a.binaries,
    a.datas,
    strip=False,
    upx=False,
    upx_exclude=[],
    name="neuboxd",
)
