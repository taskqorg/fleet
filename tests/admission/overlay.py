"""Instrument only disposable Go build inputs."""
import json
import pathlib
import sys

repo, build = map(pathlib.Path, sys.argv[1:3])
fixture = pathlib.Path(sys.argv[3]) if len(sys.argv) > 3 else repo / "tests/admission"
replacements = {}
for name, package, suffix in [
    ("coordinator", "coordinator", "_test"),
    ("wait", "coordinator", "_test"),
    ("executor", "executor", "_linux"),
    ("budget", "executor", "_linux"),
    ("owner", "executor", "_linux"),
    ("terminal", "executor", "_linux"),
]:
    source = repo / "go" / package / f"zz_admission_{name}{suffix}.go"
    assert not source.exists(), source
    replacements[str(source)] = str(fixture / f"{name}.go.in")


def instrument(name, hooks):
    source = repo / "go/executor" / name
    target = build / name
    code = source.read_text()
    for before, after in hooks:
        assert code.count(before) == 1, f"fixture hook moved in {name}"
        code = code.replace(before, after)
    target.write_text(code)
    replacements[str(source)] = str(target)


instrument("heavy_command_journal.go", [
    ("answer = phaseadmission.Fit(demand, live, reading, time.Now(), maxAge)",
     """reading = mixTerminalSample(reading)
             at := time.Now()
             answer = phaseadmission.Fit(demand, live, reading, at, maxAge)
             mixObserveFence(ticket, demand, live, reading, at, maxAge, answer)"""),
])
bind = "return o.withHeavyLocalGrant(ctx, binding, request.Tool, invocation, func(reply heavyLocalReply) error {"
encode = "if err := json.NewEncoder(socket).Encode(reply); err != nil {"
instrument("heavy_local.go", [
    (bind, "mixLightBind(o, binding, request.Tool, invocation, pid)\n" + bind),
    (encode, "mixLightObserve(o, binding, request.Tool, invocation, pid, reply)\n" + encode),
])
instrument("worker_go_phase_linux.go", [
    ("if info != nil && os.SameFile(info, entry.info) {",
     "mixCharge(at, ticket, scope, owners[scope], entry.info, info, entry.bytes, bytes)\n"
     "\t\tif info != nil && os.SameFile(info, entry.info) {"),
])
instrument("heavy_command_scope_linux.go", [
    ("return syscall.Exec(args[2], args[3:], os.Environ())",
     "if err := mixOrderProbe(); err != nil { return err }\n"
     "\treturn syscall.Exec(args[2], args[3:], os.Environ())"),
])
(build / "overlay.json").write_text(json.dumps({"Replace": replacements}))
