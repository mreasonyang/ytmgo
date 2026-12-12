"""Stage a pinned fixture encoder outside the distributable playback runtime."""
import os
from pathlib import Path
import platform
import shutil
import sys
import tempfile
import zipfile

from download import failure_category, verified


ROOT = Path(__file__).resolve().parents[2]
# Only tests use the encoder in these imageio-ffmpeg wheels. No Python
# packages are installed, and the application's decoder is always built locally.
WHEELS = {
    ("darwin", "arm64"): (
        "40/5c/f3d8a657d362cc93b81aab8feda487317da5b5d31c0e1fdfd5e986e55d17",
        "macosx_11_0_arm64", "b1ae3173414b5fc5f538a726c4e48ea97edc0d2cdc11f103afee655c463fa742"),
    ("darwin", "x86_64"): (
        "da/58/87ef68ac83f4c7690961bce288fd8e382bc5f1513860fc7f90a9c1c1c6bf",
        "macosx_10_9_intel.macosx_10_9_x86_64", "9d2baaf867088508d4a3458e61eeb30e945c4ad8016025545f66c4b5aaef0a61"),
    ("linux", "x86_64"): (
        "a0/2d/43c8522a2038e9d0e7dbdf3a61195ecc31ca576fb1527a528c877e87d973",
        "manylinux2014_x86_64", "c7e46fcec401dd990405049d2e2f475e2b397779df2519b544b8aab515195282"),
    ("win32", "amd64"): (
        "2c/c6/fa760e12a2483469e2bf5058c5faff664acf66cadb4df2ad6205b016a73d",
        "win_amd64", "02fa47c83703c37df6bfe4896aab339013f62bf02c5ebf2dce6da56af04ffc0a"),
}


def prepare(directory):
    target = (sys.platform, platform.machine().lower())
    if target not in WHEELS:
        raise RuntimeError("set YTMGO_FIXTURE_FFMPEG for this platform")
    path, tag, checksum = WHEELS[target]
    name = "imageio_ffmpeg-0.6.0-py3-none-" + tag + ".whl"
    directory.mkdir(parents=True, exist_ok=True)
    wheel = verified("https://files.pythonhosted.org/packages/" + path + "/" + name,
                     directory / name, checksum)
    output = directory / ("fixture-ffmpeg.exe" if sys.platform == "win32" else "fixture-ffmpeg")
    with zipfile.ZipFile(wheel) as archive, tempfile.TemporaryDirectory(dir=directory) as staging:
        member, = [p for p in archive.namelist() if p.startswith("imageio_ffmpeg/binaries/ffmpeg-")]
        temporary = Path(staging) / output.name
        with archive.open(member) as src, temporary.open("wb") as dst:
            shutil.copyfileobj(src, dst)
        temporary.chmod(0o755)
        os.replace(temporary, output)
    return output


if __name__ == "__main__":
    try:
        prepare(ROOT / "build/test-tools")
    except Exception as exc:
        print("Fixture encoder preparation failed:", failure_category(exc), file=sys.stderr)
        sys.exit(1)
