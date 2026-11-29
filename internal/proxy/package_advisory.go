package proxy

import (
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/stream"
)

// packageAdvisoryFor builds the NENYA-366 advisory watcher for one
// request. Sightings are delivered inline: one metric per
// (ecosystem, name) plus a capped per-request Warn — the honest shape
// for an offline advisory, which cannot verify a package's existence
// and surfaces the hallucination-squatting risk instead.
func packageAdvisoryFor(gw *gateway.NenyaGateway, agentName string) *stream.PackageAdvisory {
	return stream.NewPackageAdvisory(func(pkg stream.AdvisedPackage) {
		gw.Metrics.RecordPackageAdvisory(pkg.Ecosystem)
		gw.Logger.Warn("package-hallucination advisory: model output instructs installing a package the gateway cannot verify offline",
			"agent", agentName, "ecosystem", pkg.Ecosystem, "package", pkg.Name)
	})
}
