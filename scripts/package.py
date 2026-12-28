"""Package dist/reserved-quota.<ext> as a CLIProxyAPI plugin store ZIP."""

import re
import sys
from pathlib import Path
from zipfile import ZIP_DEFLATED, ZipFile

ROOT = Path(__file__).resolve().parents[1]
EXTENSIONS = {"linux": "so", "darwin": "dylib", "windows": "dll"}
NOTICES = ["LICENSE", "LICENSE-CLIProxyAPI", "NOTICE.md", "third_party"]


def main(goos, goarch):
    source = (ROOT / "plugin.go").read_text(encoding="utf-8")
    version = re.search(r'^const pluginVersion = "(\d+\.\d+\.\d+)"$', source, re.M)[1]
    library = f"reserved-quota.{EXTENSIONS[goos]}"
    archive = ROOT / "dist" / f"reserved-quota_{version}_{goos}_{goarch}.zip"
    with ZipFile(archive, "w", ZIP_DEFLATED) as out:
        out.write(ROOT / "dist" / library, library)
        for name in NOTICES:
            path = ROOT / name
            for file in sorted(path.iterdir()) if path.is_dir() else [path]:
                out.write(file, file.relative_to(ROOT).as_posix())
    print(archive.name)


if __name__ == "__main__":
    main(*sys.argv[1:])
