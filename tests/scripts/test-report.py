#!/usr/bin/env python3
"""Translate framework events into records and render the run folder."""
import json
import re
import sys
from collections import Counter
from pathlib import Path
from urllib.parse import quote

MODULE = "github.com/dellarb/mammothmail"
LOCATION = re.compile(r"^\s*(\S+\.(?:go|cjs)):(\d+)(?::\d+)?(?::\s*|\s+|$)(.*)")
JS_FRAME = re.compile(r"^\s*at .*?\(?(/\S*/tests/\S+\.cjs):(\d+):\d+\)?$")
DECLARATION = re.compile(r"^func ((?:Test|Example)\w+)\(", re.MULTILINE)


def relative(file):
    for prefix in ("/src/", MODULE + "/"):
        if file.startswith(prefix):
            return file[len(prefix):]
    return file


def location(line, directory):
    match = LOCATION.match(line)
    if not match and (frame := JS_FRAME.match(line)):
        file, number = frame.groups()
        return f"tests/{file.rsplit('/tests/', 1)[1]}:{number}", "engine frame"
    if match:
        file, number, message = match.groups()
        file = relative(file)
        if "/" not in file and directory:
            file = f"{directory}/{file}"
        return f"{file}:{number}", message
    return "", ""


def sources(directory):
    result = {}
    for file in sorted(Path(directory or ".").glob("*_test.go")):
        content = file.read_text(errors="replace")
        for match in DECLARATION.finditer(content):
            line = content.count("\n", 0, match.start()) + 1
            result[match[1]] = f"{file}:{line}"
    return result


def emit_go(raw, rc):
    active = {}
    started = set()
    crashed = set()
    failures = set()
    build = {}
    packages = {}
    declarations = {}
    frames = {}
    frame_owner = {}
    panics = set()

    for line in raw.open(errors="replace"):
        try:
            event = json.loads(line)
        except ValueError:
            if line.strip():
                print("NOTE @engine", line.rstrip())
            continue
        action = event["Action"]
        pkg = event.get("Package", event.get("ImportPath", ""))
        name = event.get("Test", "")
        directory = relative(pkg) if pkg != MODULE else ""
        identity = f"{pkg}::{name}" if name else f"{pkg}::@package"
        if action == "run":
            if directory not in declarations:
                declarations[directory] = sources(directory)
            source = declarations[directory].get(name.split("/")[0], "-")
            active[identity] = source
            started.add(identity)
            print("BEGIN", identity, source)
        elif name and action in {"pass", "fail", "skip"}:
            if action == "fail":
                failures.add(pkg)
                # testing logs a failure before re-panicking out of tRunner.
                # Leave that bracket open even if test2json flushed the fail event.
                if identity in panics:
                    continue
            active.pop(identity, None)
            print("TEST", action.upper(), identity, round(event.get("Elapsed", 0) * 1000))
        elif action in {"output", "build-output"}:
            for output in event.get("Output", "").splitlines():
                print("NOTE", identity, output)
                pos, message = location(output, directory)
                if pos and event.get("OutputType") == "error":
                    print(f"ASSERT {identity}\t{pos}: {message.removeprefix('ASSERT ')}")
                if output.startswith(("panic: ", "fatal error: ")):
                    panics.add(identity)
                frame = re.match(re.escape(pkg) + r"(?:_test)?\.(Test\w+)(?:\.|\()", output)
                if frame:
                    frame_owner[pkg] = frame[1]
                elif owner := frame_owner.pop(pkg, None):
                    if pos:
                        frames[(pkg, owner)] = output
        elif action == "build-fail":
            build[pkg] = identity
        elif not name and action == "fail":
            packages[pkg] = (identity, event.get("FailedBuild"))

    for identity, source in active.items():
        pkg, _, name = identity.partition("::")
        frame = frames.get((pkg, name.split("/")[0]))
        if frame and source != "-":
            pos, _ = location(frame, relative(pkg))
            if pos.rsplit(":", 1)[0] == source.rsplit(":", 1)[0]:
                print("FRAME", identity, pos)

    for identity in build.values():
        crashed.add(identity)
    for pkg, (identity, failed_build) in packages.items():
        cause = build.get(failed_build) or build.get(pkg)
        if cause:
            if cause != identity:
                print("NOTE", cause, f"prevents loading {pkg}")
        elif (pkg not in failures or identity in panics) and not any(key.startswith(pkg + "::") for key in active):
            crashed.add(identity)
    if rc and not (crashed or failures or active):
        crashed.add("@engine")
    for identity in sorted(crashed):
        print("TEST CRASH", identity, 0)
    print("SUMMARY", len(started) + len(crashed))


def emit_check(identity, rc, elapsed, raw):
    print("BEGIN", identity, identity if identity.endswith(".cjs") else "-")
    for line in raw.read_text(errors="replace").splitlines():
        print("NOTE", identity, line)
    status = "PASS" if rc == 0 else "FAIL"
    if rc not in {124, 137}:
        print("TEST", status, identity, elapsed)


def report(folder, tier, expected, rc):
    opened = {}
    results = {}
    notes = {}
    diagnostics = {}
    frames = {}
    invalid = False
    for line in sys.stdin:
        kind, _, payload = line.rstrip("\n").partition(" ")
        if kind == "BEGIN":
            identity, _, source = payload.partition(" ")
            invalid |= identity in opened or identity in results
            opened[identity] = source
        elif kind == "TEST":
            status, identity, elapsed = payload.split(" ")
            invalid |= identity in results or (status != "CRASH" and identity not in opened)
            results[identity] = (status, int(elapsed), opened.pop(identity, "-"))
        elif kind == "NOTE":
            identity, _, message = payload.partition(" ")
            notes.setdefault(identity, []).append(message)
        elif kind == "ASSERT":
            identity, _, message = payload.partition("\t")
            diagnostics.setdefault(identity, []).append(message)
        elif kind == "FRAME":
            identity, _, pos = payload.partition(" ")
            frames[identity] = pos

    for identity, source in opened.items():
        results[identity] = ("ERROR", 0, source)

    counts = Counter()
    with (folder / tier / "tests.tsv").open("w") as tests, \
         (folder / tier / "failures.txt").open("w") as failures:
        for identity, (status, elapsed, source) in results.items():
            counts[status] += 1
            print(tier, status, elapsed, identity, sep="\t", file=tests)
            output = notes.pop(identity, [])
            assertions = diagnostics.get(identity, [])
            if status in {"FAIL", "CRASH", "ERROR"}:
                package, separator, _ = identity.partition("::")
                directory = relative(package) if separator and package != MODULE else ""
                locations = [location(line, directory) for line in output]
                positions = [(pos, msg) for pos, msg in locations if pos]
                if status == "ERROR":
                    file = source.rsplit(":", 1)[0]
                    positions = [(pos, msg) for pos, msg in positions
                                 if pos.rsplit(":", 1)[0] == file and msg.startswith(("+0x", "engine frame"))]
                    # An abort may have a declaration, but only an engine frame can locate the abort.
                    positions = [(frames[identity], "last engine frame")] if identity in frames else positions[-1:]
                elif status == "FAIL" and separator:
                    # Go's tagged error records distinguish assertions from t.Log diagnostics.
                    positions = []
                for pos, msg in positions:
                    assertion = f"{pos}: {msg}"
                    if msg.startswith("ASSERT "):
                        assertion = f"{pos}: {msg[7:]}"
                    if assertion not in assertions:
                        assertions.append(assertion)
                if not assertions:
                    first = next((line.strip() for line in output
                                  if line.strip() and not line.startswith(("===", "---"))), "no engine output")
                    pos = source if status != "ERROR" else "-"
                    assertions = [f"{pos}: {first}"]
                for assertion in assertions:
                    print(f"{status} {tier}/{identity} {assertion}", file=failures)
            pkg, _, name = identity.partition("::")
            if name:
                directory = folder / "detail" / tier / quote(pkg, safe="")
                filename = quote(name, safe="")
            else:
                directory = folder / "detail" / tier
                filename = quote(identity, safe="")
            directory.mkdir(parents=True, exist_ok=True)
            detail = [f"BEGIN {identity} {source}", *[f"NOTE {identity} {line}" for line in output],
                      *[f"ASSERT {line}" for line in assertions], f"TEST {status} {identity} {elapsed}"]
            (directory / (filename + ".log")).write_text("\n".join(detail) + "\n")

        failed = sum(counts[s] for s in ("FAIL", "CRASH", "ERROR"))
        if rc and not failed:
            print(f"ERROR {tier}/@engine -: engine exit {rc} without a failure record", file=failures)
            invalid = True
        invalid |= expected != len(results) or (not rc and failed != 0)
        if invalid:
            print(f"COUNT MISMATCH {tier}: expected {expected}, rendered {len(results)}, engine exit {rc}; counts unreliable",
                  file=failures)

    print(counts["PASS"], counts["FAIL"], counts["CRASH"] + counts["ERROR"], counts["SKIP"], int(invalid))


def full(folder, query):
    candidates = []
    for row in (folder / "tests.txt").read_text().splitlines()[1:]:
        tier, _, _, identity = row.split("\t")
        pkg, _, name = identity.partition("::")
        if query not in {identity, name or identity, f"{tier}/{identity}"}:
            continue
        directory = folder / "detail" / tier
        if name:
            directory /= quote(pkg, safe="")
        candidates.append((f"{tier}/{identity}", directory / (quote(name or pkg, safe="") + ".log")))
    if len(candidates) == 1:
        print(candidates[0][1].read_text(), end="")
        return
    if candidates:
        sys.exit("Ambiguous test. Choose one of:\n" + "\n".join(name for name, _ in candidates))
    sys.exit(f"No test {query!r} in {folder}")


if __name__ == "__main__":
    mode, *args = sys.argv[1:]
    if mode == "go":
        emit_go(Path(args[0]), int(args[1]))
    elif mode == "check":
        emit_check(args[0], int(args[1]), int(args[2]), Path(args[3]))
    elif mode == "report":
        report(Path(args[0]), args[1], int(args[2]), int(args[3]))
    elif mode == "exact":
        def literal(part):
            return re.sub(r"([\\.+*?()|\[\]{}^$])", r"\\\1", part)

        print("/".join(f"^{literal(part)}$" for part in args[0].split("/")))
    elif mode == "full":
        full(Path(args[0]), args[1])
