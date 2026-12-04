# Prometheus Remote Write relabeling benchmarks

The benchmark Collector has an OTLP receiver, the Prometheus relabel processor,
and the Remote Write exporter.
The harness compares the same Collector with `write_relabel_configs` enabled
and with the configuration omitted. It runs v1 and v2 with scalar and mixed
metric batches and covers empty, nonmatching, drop, and rename policies.

From the repository root, build an amd64 Linux image with Go and Docker.

```sh
examples/prometheus-relabel/build-image.sh relabel-collector:dev
docker run --rm --platform linux/amd64 \
  --tmpfs /tmp:mode=1777 --entrypoint /relabelbench relabel-collector:dev \
  -repeats=1 -batches=2 -points=16
```

Run `go test -run '^$' -bench BenchmarkPipeline -benchmem ./internal/workload`
from this directory to measure allocations and v1 series construction on the
host. The container harness sends OTLP HTTP requests to the real Collector.
For each configuration it decodes the first batch of Remote Write requests.
It uses the baseline samples and the expected fixture-specific label edits to
check output values, labels, and timestamps. The timed interval uses the local sink.
The sink discards bodies during timing and returns the expected v2 sample count.
The harness exits with an error if it finds unexpected output or request counts.

Use [benchmark-job.yaml](benchmark-job.yaml) on an amd64 Kubernetes cluster.
Set the image to a pullable digest and configure an image pull secret if the
registry requires one. Capture Job logs as JSON Lines before the Job expires.
The Collector and sink use loopback within the Job. It needs no Service or
Kubernetes API permissions.

## Compare with the processor

On Linux, build the Collector and pass the same binary to `-collector` and
`-processor-collector`. This adds the processor pipeline to the comparison.

```sh
go build -o /tmp/relabel-exporter-collector ./cmd/collector
go run ./cmd/bench -collector=/tmp/relabel-exporter-collector \
  -processor-collector=/tmp/relabel-exporter-collector
```

In the container, pass `-processor-collector=/relabel-collector`.
See the [performance report](PERFORMANCE.md) for the earlier comparison and
the [proposal](PROPOSAL.md) and [implementation plan](IMPLEMENTATION_PLAN.md)
for the prototype design.
