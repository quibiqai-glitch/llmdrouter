#!/usr/bin/env python3
"""Execute R2 mutants M1-M6 against TestScopeBuffer_ tests. Control must pass;
each mutant is KILLED if tests fail, SURVIVED if they pass."""
import pathlib, subprocess, sys

F = pathlib.Path("pkg/epp/datalayer/endpoint_scope.go")
ORIG = F.read_text()

def run(label):
    p = subprocess.run(["go", "test", "./pkg/epp/datalayer/", "-run", "TestScopeBuffer_",
                        "-count=1", "-timeout", "300s"],
                       capture_output=True, text=True)
    tail = [l for l in (p.stdout + p.stderr).splitlines() if "FAIL" in l or "ok " in l][-6:]
    print(f"== {label}: exit={p.returncode}")
    for l in tail:
        print("   ", l)
    return p.returncode

def mutant(label, edits):
    src = ORIG
    for old, new in edits:
        assert src.count(old) == 1, f"{label}: pattern count {src.count(old)} for {old[:60]!r}"
        src = src.replace(old, new)
    F.write_text(src)
    try:
        rc = run(label)
    finally:
        F.write_text(ORIG)
    print(f"== {label}: {'KILLED' if rc != 0 else 'SURVIVED'}")
    return rc != 0

results = {}
results["control"] = run("control (unmutated)") == 0

# M1 generation compare removed
results["M1"] = mutant("M1 active() always true", [
    ("return s.generation.Load() == generation", "return true // mutant M1"),
])
# M2 initScope spec published before generation moves
results["M2"] = mutant("M2 spec-before-generation order swap", [
    ("\tb.generation++\n\tb.scope.generation.Store(uint64(b.generation))\n\tb.scope.violations.mu.Lock()",
     "\tb.scope.spec.Store(spec) // mutant M2\n\tb.generation++\n\tb.scope.generation.Store(uint64(b.generation))\n\tb.scope.violations.mu.Lock()"),
])
# M3 scoped request reused (embedded) instead of fresh copy
results["M3"] = mutant("M3 scopedReq reused across calls", [
    ("\tscope      invocationScope\n\tgeneration uint32\n}",
     "\tscope      invocationScope\n\tgeneration uint32\n\tscopedReq  *fwksched.InferenceRequest // mutant M3\n}"),
    ("\tscope := b.initScope(logger, extensionPoint, p)\n\tvar scopedReq *fwksched.InferenceRequest\n\tif request != nil {\n\t\tscopedReq = request.WithAttributeScope(scope, uint64(b.generation))\n\t}",
     "\tscope := b.initScope(logger, extensionPoint, p)\n\tvar scopedReq *fwksched.InferenceRequest\n\tif request != nil {\n\t\tif b.scopedReq == nil {\n\t\t\tb.scopedReq = request.WithAttributeScope(scope, uint64(b.generation))\n\t\t} else {\n\t\t\t*b.scopedReq = *request.WithAttributeScope(scope, uint64(b.generation))\n\t\t}\n\t\tscopedReq = b.scopedReq\n\t}"),
])
# M4 detached uses embedded scope
results["M4"] = mutant("M4 detached uses embedded scope", [
    ("\tscope := newInvocationScope(logger, extensionPoint, p)\n\tb.generation++\n\tscope.generation.Store(uint64(b.generation))",
     "\tscope := b.initScope(logger, extensionPoint, p) // mutant M4"),
])
# M5 stale access records violation into next invocation
results["M5"] = mutant("M5 stale reject records violation", [
    ("func (s *invocationScope) checkPut(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {\n\tspec := s.spec.Load()\n\tif !s.active(generation) {\n\t\treturn false, false\n\t}",
     "func (s *invocationScope) checkPut(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {\n\tspec := s.spec.Load()\n\tif !s.active(generation) {\n\t\treturn false, true // mutant M5\n\t}"),
    ("func (s *invocationScope) checkGet(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {\n\tspec := s.spec.Load()\n\tif !s.active(generation) {\n\t\treturn false, false\n\t}",
     "func (s *invocationScope) checkGet(key fwkplugin.DataKey, generation uint64) (allowed, active bool) {\n\tspec := s.spec.Load()\n\tif !s.active(generation) {\n\t\treturn false, true // mutant M5\n\t}"),
    ("\ts.violations.mu.Lock()\n\tif !s.active(generation) {",
     "\ts.violations.mu.Lock()\n\tif false { // mutant M5"),
])
# M6 Owns generation check removed
results["M6"] = mutant("M6 Owns without generation", [
    ("return se != nil && b.lastScope != nil && se.scope == b.lastScope && se.generation == b.generation",
     "return se != nil && b.lastScope != nil && se.scope == b.lastScope // mutant M6"),
])

print("SUMMARY", results)
sys.exit(0 if results["control"] else 1)
