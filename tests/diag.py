"""Temporary: locate the macOS host abort. Not for main."""

import os
import subprocess
import sys
import traceback
from pathlib import Path

sys.path.insert(0, str(Path(__file__).parent))
import smoke  # noqa: E402

real = subprocess.Popen
LLDB = ["lldb", "-b"]
for command in (
    "settings set target.process.follow-fork-mode parent",
    "breakpoint set -n abort -n __abort_with_payload -n abort_with_payload",
    "run",
    "thread list",
    "bt",
    "register read",
    "image list -b",
    "bt all",
):
    LLDB += ["-o", command]
LLDB += ["-O", "process handle -s false -p true -n false SIGURG SIGPIPE SIGWINCH SIGCHLD"]


def under_lldb(args, **kw):
    kw["env"] = dict(kw["env"], GOTRACEBACK="crash")
    return real([*LLDB, "--", *map(str, args)], **kw)


def attempt(label, cpa, archive, debug=False):
    print(f"##### {label}", flush=True)
    subprocess.Popen = under_lldb if debug else real
    try:
        smoke.main(Path(cpa).resolve(), Path(archive).resolve())
        print(f"RESULT {label}: ok", flush=True)
    except BaseException as error:
        traceback.print_exc(limit=1)
        print(f"RESULT {label}: {error!r}"[:300], flush=True)
    finally:
        subprocess.Popen = real


built, official, archive = sys.argv[1:4]
for n in range(3):
    attempt(f"built-host-{n}", built, archive)
for n in range(3):
    attempt(f"official-host-{n}", official, archive)
smoke.excerpt.__defaults__ = (60000,)
attempt("built-host-lldb", built, archive, True)
os._exit(0)
