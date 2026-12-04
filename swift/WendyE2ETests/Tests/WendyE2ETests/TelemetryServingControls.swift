import Testing

struct TelemetryServingControls {
    @Test func requiresEachInjectedSettingOnceForTheCorrectApplicationAndPort() throws {
        let entries = [
            "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:12345",
            "OTEL_EXPORTER_OTLP_PROTOCOL=grpc",
            "OTEL_SERVICE_NAME=selected_web",
            "OTEL_RESOURCE_ATTRIBUTES=wendy.app.name=selected",
        ]
        try TelemetryServingApps.verifyInjection(entries + ["OTHER=x"], app: "selected", receiver: 12345)
        for i in entries.indices {
            var missing = entries
            missing.remove(at: i)
            for invalid in [missing, entries + [entries[i]], missing + [entries[i] + "-wrong"]] {
                #expect(throws: TelemetryStreamSignals.Invalid.self) {
                    try TelemetryServingApps.verifyInjection(invalid, app: "selected", receiver: 12345)
                }
            }
        }
    }

    @Test func taskTableAcceptsNeighborsAndRejectsDuplicateOrStoppedTasks() throws {
        let header = "TASK PID STATUS\n"
        let row = "selected_web 123 RUNNING\n"
        let tasks = try TelemetryServingApps.runningTasks(header + row + "other 456 RUNNING\n")
        #expect(tasks == ["selected_web": 123, "other": 456])
        for bad in ["bad header", header + row + row, header + row + "other 0 RUNNING", header + row + "other 456 STOPPED"] {
            #expect(throws: TelemetryStreamSignals.Invalid.self) { try TelemetryServingApps.runningTasks(bad) }
        }
    }
}
