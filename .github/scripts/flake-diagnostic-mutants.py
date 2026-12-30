from pathlib import Path
import os
import subprocess

# Per package: the tests that must kill the mutants, and (name, file, before, after, expected output).
PROBES = {
    './internal/serve/server/server': ('^Test(PanicTimelineReportsOnlyOnFailure|ListenerReportOnlyOnFailure|ListenerSnapshotCountsConnectionStates)$', [
        ('listener-unconditional', 'internal/serve/server/server/listener_failure_report_test.go', 'if !t.Failed() {', 'if false {', 'successful test emitted or collected listener diagnostics'),
        ('listener-missing', 'internal/serve/server/server/listener_failure_report_test.go', 'if !t.Failed() {', 'if true {', 'snapshot calls=0'),
        ('listener-no-timeline', 'internal/serve/server/server/listener_failure_report_test.go', '+ tl.String() +', '+ "" +', 'report lacks'),
    ]),
    './internal/serve/server/hub': ('^TestPanicTimelineReportsOnlyOnFailure$', [
        ('panic-unconditional', 'internal/serve/server/hub/panic_timeline_test.go', 'if !t.Failed() {', 'if false {', 'successful test emitted diagnostics'),
        ('panic-missing', 'internal/serve/server/hub/panic_timeline_test.go', 'if !t.Failed() {', 'if true {', 'report lacks'),
        ('panic-no-state', 'internal/serve/server/hub/panic_timeline_test.go', 'state = snapshot()', 'state = ""', 'report lacks'),
    ]),
    './internal/session/run/sessionrun': ('^Test(PumpReportOnlyOnFailure|PumpQueueReportRetainsReadErrors|PumpQueueSnapshotBeforeFirstLeaseAndOnReadError|PumpFailureReportCarriesTimelineAndPumpState)$', [
        ('pump-unconditional', 'internal/session/run/sessiontest/timeline.go', 'if !t.Failed() {', 'if false {', 'successful test emitted or collected diagnostics'),
        ('pump-missing', 'internal/session/run/sessiontest/timeline.go', 'if !t.Failed() {', 'if true {', 'failure report calls=0'),
        ('pump-no-timeline', 'internal/session/run/sessiontest/timeline.go', 'strings.Join(tl.events, "\\n")', '""', 'report lacks'),
        ('queue-no-state', 'internal/session/run/sessionrun/pump_queue_report_test.go', 'e.Status, e.Attempts, e.LeasedBy', '"", e.Attempts, e.LeasedBy', 'pending row missing'),
        ('queue-no-read-error', 'internal/session/run/sessionrun/pump_queue_report_test.go', 'err, time.Since(began)', 'nil, time.Since(began)', 'read error missing'),
    ]),
}


def main():
    package = os.environ['TEST_PACKAGE']
    if package not in PROBES:
        raise SystemExit('unsupported package: ' + package)
    tests, mutants = PROBES[package]
    command = ['go', 'test', '-p', '1', '-parallel', '1', '-count=1', '-timeout=10m', '-run', tests, package]
    result = subprocess.run(command, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
    Path('diagnostic-baseline.log').write_text(result.stdout)
    if result.returncode:
        print(result.stdout)
        raise SystemExit(result.returncode)

    for name, filename, before, after, expected in mutants:
        path = Path(filename)
        original = path.read_text()
        if original.count(before) != 1:
            raise SystemExit('mutant target is not unique: ' + name)
        try:
            path.write_text(original.replace(before, after))
            result = subprocess.run(command, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            Path('diagnostic-' + name + '.log').write_text(result.stdout)
            if result.returncode == 0 or expected not in result.stdout:
                print(result.stdout)
                raise SystemExit('mutant not killed by its assertion: ' + name)
        finally:
            path.write_text(original)


if __name__ == '__main__':
    main()
