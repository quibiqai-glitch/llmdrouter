/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	compbasemetrics "k8s.io/component-base/metrics"

	"github.com/llm-d/llm-d-router/pkg/common/request"
)

// NestedTransferCollectors returns scrape-time counters for nested
// transfer-field sanitization under subsystem. The values come from the
// process-wide counters in pkg/common/request, so registering these adds no
// work to the request path: each counter is read only when scraped, and a
// find-then-strip caller counts the same group twice (scan prevalence, not
// requests). The share of raw groups that skipped decoding is
// nested_transfer_raw_fast_path_total / nested_transfer_raw_groups_total;
// raw_fast_path + raw_decoded == raw_groups. Because the source counters run
// since process start, these collectors cannot be reset.
func NestedTransferCollectors(subsystem string) []prometheus.Collector {
	counter := func(name, help string, value func(request.NestedTransferStats) uint64) prometheus.Collector {
		return prometheus.NewCounterFunc(
			prometheus.CounterOpts{
				Subsystem: subsystem,
				Name:      name,
				Help:      HelpMsgWithStability(help, compbasemetrics.ALPHA),
			},
			func() float64 { return float64(value(request.NestedTransferStatsSnapshot())) },
		)
	}
	return []prometheus.Collector{
		counter("nested_transfer_raw_groups_total",
			"Total nested transfer-field groups scanned in raw JSON form.",
			func(s request.NestedTransferStats) uint64 { return s.RawGroups }),
		counter("nested_transfer_raw_fast_path_total",
			"Total raw nested transfer-field groups proven free of transfer leaves without decoding.",
			func(s request.NestedTransferStats) uint64 { return s.RawFastPath }),
		counter("nested_transfer_raw_decoded_total",
			"Total raw nested transfer-field groups that took the decode path during sanitization.",
			func(s request.NestedTransferStats) uint64 { return s.RawDecoded }),
		counter("nested_transfer_map_groups_total",
			"Total nested transfer-field groups scanned in already-decoded map form.",
			func(s request.NestedTransferStats) uint64 { return s.MapGroups }),
		counter("nested_transfer_leaves_found_total",
			"Total nested transfer-field leaf copies found during sanitization scans.",
			func(s request.NestedTransferStats) uint64 { return s.LeavesFound }),
	}
}
