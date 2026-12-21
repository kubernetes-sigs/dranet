/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
)

const microsecondsPerSecond = 1e6

var rdmaMetricLabels = []string{
	"node",
	"pod",
	"namespace",
	"workload_name",
	"rdma_device",
	"interface_name",
	"rdma_pci_address",
}

type trackerKey struct {
	podUID     types.UID
	rdmaDevice string
}

type counterSeriesTracker struct {
	initialized bool
	lastRaw     uint64
	accumulated uint64
}

func (t *counterSeriesTracker) initIfNeeded(seed uint64) {
	if !t.initialized {
		t.initialized = true
		t.lastRaw = seed
		t.accumulated = 0
	}
}

// advance64 updates a 64-bit hardware counter tracker and returns the cumulative
// delta since baseline. If currentRaw < lastRaw, the NIC hardware reset its
// counters to 0, so currentRaw is added monotonically without uint64 underflow.
func (t *counterSeriesTracker) advance64(currentRaw uint64) (uint64, bool) {
	if currentRaw >= t.lastRaw {
		t.accumulated += currentRaw - t.lastRaw
		t.lastRaw = currentRaw
		return t.accumulated, false
	}
	// Hardware counter reset.
	t.accumulated += currentRaw
	t.lastRaw = currentRaw
	return t.accumulated, true
}

// advanceMaybeUint32 updates a hardware counter that may wrap at math.MaxUint32
// (such as hw_counters/roce_adp_retrans and out_of_buffer). It distinguishes a
// 32-bit wrap from a NIC hardware reset using hwReset (derived from the 64-bit
// port counters).
func (t *counterSeriesTracker) advanceMaybeUint32(currentRaw uint64, hwReset bool) uint64 {
	if currentRaw >= t.lastRaw {
		t.accumulated += currentRaw - t.lastRaw
		t.lastRaw = currentRaw
		return t.accumulated
	}
	if !hwReset && t.lastRaw <= math.MaxUint32 && t.lastRaw > 0x80000000 && currentRaw <= math.MaxUint32 {
		wrapDelta := (uint64(math.MaxUint32) - t.lastRaw + 1) + currentRaw
		t.accumulated += wrapDelta
		t.lastRaw = currentRaw
		return t.accumulated
	}
	// Hardware counter reset.
	t.accumulated += currentRaw
	t.lastRaw = currentRaw
	return t.accumulated
}

type deviceSeriesTrackers struct {
	txBytes       counterSeriesTracker
	rxBytes       counterSeriesTracker
	txPackets     counterSeriesTracker
	rxPackets     counterSeriesTracker
	roceRetrans   counterSeriesTracker
	rxOutOfBuffer counterSeriesTracker
	pfcPauseUs    map[int]*counterSeriesTracker
}

func (d *deviceSeriesTrackers) pfcTracker(prio int) *counterSeriesTracker {
	if d.pfcPauseUs == nil {
		d.pfcPauseUs = make(map[int]*counterSeriesTracker)
	}
	tr, ok := d.pfcPauseUs[prio]
	if !ok {
		tr = &counterSeriesTracker{}
		d.pfcPauseUs[prio] = tr
	}
	return tr
}

// RDMACollector implements prometheus.Collector for Pod-attributed RDMA telemetry.
// Collection is strictly scrape-driven with zero background polling goroutines.
type RDMACollector struct {
	nodeName       string
	source         AllocationSource
	rdmaSharedMode bool
	reader         CounterReader
	pfcReader      PFCReader

	txBytesDesc          *prometheus.Desc
	rxBytesDesc          *prometheus.Desc
	txPacketsDesc        *prometheus.Desc
	rxPacketsDesc        *prometheus.Desc
	roceRetransDesc      *prometheus.Desc
	rxOutOfBufferDesc    *prometheus.Desc
	pfcPauseDurationDesc *prometheus.Desc
	linkStatusDesc       *prometheus.Desc

	exclusiveWarnOnce sync.Once

	mu       sync.Mutex
	trackers map[trackerKey]*deviceSeriesTrackers
}

// Compile-time interface check.
var _ prometheus.Collector = (*RDMACollector)(nil)

// NewRDMACollector creates an RDMACollector for nodeName backed by source.
// If reader is nil, a default SysfsReader("/sys") is used. If pfcReader is nil,
// a default EthtoolPFCReader is used.
func NewRDMACollector(nodeName string, source AllocationSource, rdmaSharedMode bool, reader CounterReader, pfcReader PFCReader) *RDMACollector {
	if reader == nil {
		reader = NewSysfsReader("")
	}
	if pfcReader == nil {
		pfcReader = NewEthtoolPFCReader()
	}

	pfcLabels := make([]string, len(rdmaMetricLabels)+1)
	copy(pfcLabels, rdmaMetricLabels)
	pfcLabels[len(rdmaMetricLabels)] = "priority"

	return &RDMACollector{
		nodeName:       nodeName,
		source:         source,
		rdmaSharedMode: rdmaSharedMode,
		reader:         reader,
		pfcReader:      pfcReader,
		txBytesDesc: prometheus.NewDesc(
			"network_rdma_tx_bytes_total",
			"Total RDMA bytes transmitted (converted from 4-byte port_xmit_data words).",
			rdmaMetricLabels, nil,
		),
		rxBytesDesc: prometheus.NewDesc(
			"network_rdma_rx_bytes_total",
			"Total RDMA bytes received (converted from 4-byte port_rcv_data words).",
			rdmaMetricLabels, nil,
		),
		txPacketsDesc: prometheus.NewDesc(
			"network_rdma_tx_packets_total",
			"Total RDMA packets transmitted.",
			rdmaMetricLabels, nil,
		),
		rxPacketsDesc: prometheus.NewDesc(
			"network_rdma_rx_packets_total",
			"Total RDMA packets received.",
			rdmaMetricLabels, nil,
		),
		roceRetransDesc: prometheus.NewDesc(
			"network_rdma_roce_retransmissions_total",
			"Total RoCE adaptive retransmissions (hw_counters/roce_adp_retrans).",
			rdmaMetricLabels, nil,
		),
		rxOutOfBufferDesc: prometheus.NewDesc(
			"network_rdma_errors_rx_out_of_buffer_total",
			"Total RDMA receive out-of-buffer drops (hw_counters/out_of_buffer).",
			rdmaMetricLabels, nil,
		),
		pfcPauseDurationDesc: prometheus.NewDesc(
			"network_rdma_pfc_pause_duration_seconds_total",
			"Total RX Priority Flow Control (PFC) pause duration in seconds per priority (converted from ethtool rx_prio*_pause_duration microseconds).",
			pfcLabels, nil,
		),
		linkStatusDesc: prometheus.NewDesc(
			"network_rdma_link_status",
			"RDMA port link state (1 if ACTIVE, 0 otherwise).",
			rdmaMetricLabels, nil,
		),
		trackers: make(map[trackerKey]*deviceSeriesTrackers),
	}
}

// Describe sends the metric descriptors produced by RDMACollector to ch.
func (c *RDMACollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.txBytesDesc
	ch <- c.rxBytesDesc
	ch <- c.txPacketsDesc
	ch <- c.rxPacketsDesc
	ch <- c.roceRetransDesc
	ch <- c.rxOutOfBufferDesc
	ch <- c.pfcPauseDurationDesc
	ch <- c.linkStatusDesc
}

// Collect reads hardware counters for all currently allocated RDMA devices and
// emits Pod-baselined Prometheus metrics on ch. Hardware reads happen outside
// both the AllocationSource lock and c.mu.
func (c *RDMACollector) Collect(ch chan<- prometheus.Metric) {
	if c.source == nil {
		return
	}

	// Snapshot allocations first so hardware I/O never holds the store lock.
	allocs := c.source.GetAllocatedRDMADevices()
	byRDMADev := make(map[string][]AllocatedRDMADevice, len(allocs))
	for _, a := range allocs {
		if a.RDMADevice == "" {
			continue
		}
		byRDMADev[a.RDMADevice] = append(byRDMADev[a.RDMADevice], a)
	}

	rdmaDevs := make([]string, 0, len(byRDMADev))
	for dev := range byRDMADev {
		rdmaDevs = append(rdmaDevs, dev)
	}
	sort.Strings(rdmaDevs)

	type scrapeTarget struct {
		key              trackerKey
		podName          string
		podNamespace     string
		workloadName     string
		rdmaNetNS        string
		podNetNS         string
		rdmaDevice       string
		interfaceName    string
		podInterfaceName string
		netdevOnHost     bool
		pciAddress       string
		baseline         *RDMABaseline
	}

	targets := make([]scrapeTarget, 0, len(rdmaDevs))
	for _, dev := range rdmaDevs {
		group := byRDMADev[dev]
		sort.Slice(group, func(i, j int) bool {
			return group[i].PodUID < group[j].PodUID
		})
		isShared := len(group) > 1 || group[0].Shared
		first := group[0]

		var rdmaNetNS string
		if !c.rdmaSharedMode {
			rdmaNetNS = first.PodNetNS
		}

		if isShared {
			// Port-level counters cannot be split across multiple Pods sharing
			// one RDMA device, so emit once without Pod attribution.
			var chosenBaseline *RDMABaseline
			for _, item := range group {
				if item.Baseline != nil {
					chosenBaseline = item.Baseline
					break
				}
			}
			targets = append(targets, scrapeTarget{
				key:              trackerKey{podUID: "", rdmaDevice: dev},
				rdmaNetNS:        rdmaNetNS,
				podNetNS:         first.PodNetNS,
				rdmaDevice:       dev,
				interfaceName:    first.InterfaceName,
				podInterfaceName: first.PodInterfaceName,
				netdevOnHost:     first.NetdevOnHost,
				pciAddress:       first.PCIAddress,
				baseline:         chosenBaseline,
			})
			continue
		}

		targets = append(targets, scrapeTarget{
			key:              trackerKey{podUID: first.PodUID, rdmaDevice: dev},
			podName:          first.PodName,
			podNamespace:     first.PodNamespace,
			workloadName:     first.WorkloadName,
			rdmaNetNS:        rdmaNetNS,
			podNetNS:         first.PodNetNS,
			rdmaDevice:       dev,
			interfaceName:    first.InterfaceName,
			podInterfaceName: first.PodInterfaceName,
			netdevOnHost:     first.NetdevOnHost,
			pciAddress:       first.PCIAddress,
			baseline:         first.Baseline,
		})
	}

	// Read hardware counters outside c.mu.
	type readOutcome struct {
		target scrapeTarget
		raw    RawRDMACounters
		pfcUs  map[int]uint64
	}
	outcomes := make([]readOutcome, 0, len(targets))
	activeKeys := make(map[trackerKey]struct{}, len(targets))
	for _, t := range targets {
		activeKeys[t.key] = struct{}{}
		raw, err := c.reader.ReadCounters(t.rdmaDevice, t.rdmaNetNS)
		if err != nil {
			if errors.Is(err, ErrExclusiveModeUnsupported) {
				c.exclusiveWarnOnce.Do(func() {
					klog.Warningf("RDMACollector: %v; skipping RDMA metrics for devices in Pod network namespaces", ErrExclusiveModeUnsupported)
				})
			}
			klog.V(4).Infof("RDMACollector: skipping %s (pod=%q): failed to read counters: %v", t.rdmaDevice, t.podName, err)
			continue
		}

		// Ethtool PFC reads are decoupled from RDMA netns mode: in shared RDMA
		// mode, a passthrough netdev still moves into the Pod netns while an
		// IPVLAN/MACVLAN parent PF stays on the host. IB-only devices have an
		// empty interfaceName and skip ethtool entirely.
		var pfcUs map[int]uint64
		if t.interfaceName != "" {
			pfcIf, pfcNS := t.interfaceName, ""
			if !t.netdevOnHost && t.podNetNS != "" {
				pfcNS = t.podNetNS
				if t.podInterfaceName != "" {
					pfcIf = t.podInterfaceName
				}
			}
			pfcUs, err = c.pfcReader.ReadPFCPauseDurationUs(t.rdmaDevice, pfcIf, pfcNS)
			if err != nil {
				klog.V(4).Infof("RDMACollector: skipping PFC counters for %s (if=%q, netns=%q): %v", t.rdmaDevice, pfcIf, pfcNS, err)
				pfcUs = nil
			}
		}

		outcomes = append(outcomes, readOutcome{target: t, raw: raw, pfcUs: pfcUs})
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Prune state for released Pods / devices immediately so memory stays bounded
	// to the number of NICs on the node and re-allocated Pods start fresh.
	for k := range c.trackers {
		if _, ok := activeKeys[k]; !ok {
			delete(c.trackers, k)
		}
	}

	for _, item := range outcomes {
		t := item.target
		raw := item.raw

		tr, ok := c.trackers[t.key]
		if !ok {
			tr = &deviceSeriesTrackers{}
			c.trackers[t.key] = tr
		}

		if t.baseline != nil {
			tr.txBytes.initIfNeeded(t.baseline.TxBytes)
			tr.rxBytes.initIfNeeded(t.baseline.RxBytes)
			tr.txPackets.initIfNeeded(t.baseline.TxPackets)
			tr.rxPackets.initIfNeeded(t.baseline.RxPackets)
			if t.baseline.HasRoCERetrans {
				tr.roceRetrans.initIfNeeded(t.baseline.RoCERetrans)
			}
			if t.baseline.HasRxOutOfBuffer {
				tr.rxOutOfBuffer.initIfNeeded(t.baseline.RxOutOfBuffer)
			}
			for prio, baseVal := range t.baseline.PFCPauseDurationUs {
				tr.pfcTracker(prio).initIfNeeded(baseVal)
			}
		} else {
			// Fail-open fallback when baseline read failed at PrepareResourceClaims:
			// seed on first successful scrape so counters start cleanly at 0.
			tr.txBytes.initIfNeeded(raw.TxBytes)
			tr.rxBytes.initIfNeeded(raw.RxBytes)
			tr.txPackets.initIfNeeded(raw.TxPackets)
			tr.rxPackets.initIfNeeded(raw.RxPackets)
		}

		txBytesVal, txByteReset := tr.txBytes.advance64(raw.TxBytes)
		rxBytesVal, rxByteReset := tr.rxBytes.advance64(raw.RxBytes)
		txPktsVal, txPktReset := tr.txPackets.advance64(raw.TxPackets)
		rxPktsVal, rxPktReset := tr.rxPackets.advance64(raw.RxPackets)
		hwReset := txByteReset || rxByteReset || txPktReset || rxPktReset

		labels := []string{
			c.nodeName,
			t.podName,
			t.podNamespace,
			t.workloadName,
			t.rdmaDevice,
			t.interfaceName,
			t.pciAddress,
		}

		ch <- prometheus.MustNewConstMetric(c.txBytesDesc, prometheus.CounterValue, float64(txBytesVal), labels...)
		ch <- prometheus.MustNewConstMetric(c.rxBytesDesc, prometheus.CounterValue, float64(rxBytesVal), labels...)
		ch <- prometheus.MustNewConstMetric(c.txPacketsDesc, prometheus.CounterValue, float64(txPktsVal), labels...)
		ch <- prometheus.MustNewConstMetric(c.rxPacketsDesc, prometheus.CounterValue, float64(rxPktsVal), labels...)

		if raw.HasRoCERetrans {
			tr.roceRetrans.initIfNeeded(raw.RoCERetrans)
			retransVal := tr.roceRetrans.advanceMaybeUint32(raw.RoCERetrans, hwReset)
			ch <- prometheus.MustNewConstMetric(c.roceRetransDesc, prometheus.CounterValue, float64(retransVal), labels...)
		}

		if raw.HasRxOutOfBuffer {
			tr.rxOutOfBuffer.initIfNeeded(raw.RxOutOfBuffer)
			oobVal := tr.rxOutOfBuffer.advanceMaybeUint32(raw.RxOutOfBuffer, hwReset)
			ch <- prometheus.MustNewConstMetric(c.rxOutOfBufferDesc, prometheus.CounterValue, float64(oobVal), labels...)
		}

		if len(item.pfcUs) > 0 {
			prios := make([]int, 0, len(item.pfcUs))
			for prio := range item.pfcUs {
				prios = append(prios, prio)
			}
			sort.Ints(prios)

			pfcLabelVals := make([]string, len(labels)+1)
			copy(pfcLabelVals, labels)
			for _, prio := range prios {
				pt := tr.pfcTracker(prio)
				pt.initIfNeeded(item.pfcUs[prio])
				deltaUs, _ := pt.advance64(item.pfcUs[prio])
				pfcLabelVals[len(labels)] = strconv.Itoa(prio)
				ch <- prometheus.MustNewConstMetric(
					c.pfcPauseDurationDesc,
					prometheus.CounterValue,
					float64(deltaUs)/microsecondsPerSecond,
					pfcLabelVals...,
				)
			}
		}

		if raw.HasLinkState {
			linkVal := 0.0
			if raw.LinkActive {
				linkVal = 1.0
			}
			ch <- prometheus.MustNewConstMetric(c.linkStatusDesc, prometheus.GaugeValue, linkVal, labels...)
		}
	}
}
