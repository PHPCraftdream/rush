"""Write the license texts of everything linked into the published binary.

Inputs: `go list -deps` rows (module path, version, module dir, package dir,
tab separated), the Go root, and `pnpm licenses list --prod --json`.
"""

import argparse
import json
import pathlib
import re
import sys

LICENSE_NAME = re.compile(r"^(licen[cs]e|copying|copyright|notice|patents|unlicense)([-._].*)?$", re.IGNORECASE)
NOT_A_TEXT = {".go", ".js", ".mjs", ".cjs", ".ts", ".json"}


def license_files(directory):
    return sorted(
        p for p in pathlib.Path(directory).iterdir()
        if p.is_file() and LICENSE_NAME.match(p.name) and p.suffix.lower() not in NOT_A_TEXT
    )


def _section(title, files, root):
    parts = ["=" * 78, title, "=" * 78]
    for path in files:
        parts += ["", f"--- {path.relative_to(root).as_posix()} ---", "",
                  path.read_text(encoding="utf-8", errors="replace").strip()]
    return "\n".join(parts) + "\n"


def go_sections(rows):
    modules = {}
    for row in rows:
        if not row.strip():
            continue
        path, version, module_dir, package_dir = row.rstrip("\r\n").split("\t")
        root = pathlib.Path(module_dir)
        files = modules.setdefault((path, version, root), set())
        current = pathlib.Path(package_dir)
        # Vendored code inside a module carries its own license next to it.
        while current != root and root in current.parents:
            files.update(license_files(current))
            current = current.parent
        files.update(license_files(root))
    if not modules:
        raise ValueError("no Go modules listed")
    missing = sorted(path for (path, _, _), files in modules.items() if not files)
    if missing:
        raise ValueError("Go modules without a license file: " + ", ".join(missing))
    return [_section(f"{path} {version}", sorted(files), root)
            for (path, version, root), files in sorted(modules.items())]


def npm_sections(data):
    sections = []
    for license_name, packages in sorted(data.items()):
        for package in packages:
            paths = package.get("paths") or []
            if not paths:
                raise ValueError(f"no install path for npm package {package.get('name')}")
            for path in paths:
                root = pathlib.Path(path)
                version = json.loads((root / "package.json").read_text(encoding="utf-8")).get("version", "")
                title = f"{package['name']} {version} ({license_name})"
                files = license_files(root)
                section = _section(title, files, root)
                if not files:
                    section += f"\nThe package ships no license file; declared license: {license_name}.\n"
                    if package.get("author"):
                        section += f"Author: {package['author']}\n"
                sections.append(section)
    if not sections:
        raise ValueError("no npm packages listed")
    return sorted(set(sections))


def render(go_rows, goroot, pnpm):
    goroot = pathlib.Path(goroot)
    stdlib = license_files(goroot)
    if not stdlib:
        raise ValueError("no license file in the Go root")
    header = "Third-party software included in this package, with its license texts.\n"
    return "\n".join([header, _section("Go standard library and runtime", stdlib, goroot),
                      *go_sections(go_rows), *npm_sections(pnpm)])


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go-list", action="append", required=True)
    parser.add_argument("--goroot", required=True)
    parser.add_argument("--pnpm-json", required=True)
    parser.add_argument("--out", required=True)
    args = parser.parse_args(argv)
    rows = []
    for name in args.go_list:
        rows += pathlib.Path(name).read_text(encoding="utf-8").splitlines()
    pnpm = json.loads(pathlib.Path(args.pnpm_json).read_text(encoding="utf-8"))
    try:
        text = render(rows, args.goroot, pnpm)
    except (OSError, ValueError) as exc:
        print(f"::error::{exc}", file=sys.stderr)
        return 1
    pathlib.Path(args.out).write_text(text, encoding="utf-8", newline="\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
