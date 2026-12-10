Run the read-only live snapshot test from the repository root against an existing local sensor simulator, choosing an artifact directory outside the repository:

```sh
WENDY_MESH_SENSOR_URL=http://127.0.0.1:8925 \
WENDY_MESH_REPORT_DIR=/tmp/wendy-live-mesh-report \
go test ./go/world/production/agentmodule -run '^TestLiveSensorSnapshotOverAuthenticatedWendyNet$' -count=1 -v
```

Set `WENDY_MESH_REQUIRE_SIGHTING=1` to wait for an accepted camera observation in the first batch, or `WENDY_MESH_BATCHES=3` to verify three newer pose batches through the same nodes (bounded 1–5, default 1). Each batch verifies fresh records and fetches its source sensor/map JSON by digest through real Wendy Net routers and authenticated replicas using test-only commissioning; RGB/depth images remain references, not fetched media, and it does not start missions, grant motion authority, exercise Linux app attribution or prove continuous deployment.
