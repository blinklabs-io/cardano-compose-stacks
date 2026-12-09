// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package analysis

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var nodeLogName = regexp.MustCompile(
	`^p([0-9]+)(?:[._-].*)?\.log(?:\.[0-9]+)?$`,
)

// fileState tracks the read position within a single log file so that
// successive checks only process new lines.
type fileState struct {
	path     string
	nodeID   string
	identity string
	offset   int64
	// consumed hashes every byte before offset to detect in-place rewrites.
	consumed []byte
	warned   bool
}

type ingestionStats struct {
	nodeFiles      map[string]struct{}
	nodeReadable   map[string]struct{}
	nodeBytes      int64
	nodeEvents     int
	openFailures   int
	txpumpReadable bool
	txpumpEvents   int
}

// Analyzer reads node log files, parses events, and reports Antithesis
// assertions on each check interval.
type Analyzer struct {
	cfg                 *Config
	metrics             *Metrics
	files               map[string]*fileState // keyed by file path
	filesByIdentity     map[string]*fileState
	logger              *slog.Logger
	setupDone           bool
	setupComplete       func()
	ingestion           ingestionStats
	observabilityWarned bool
	walkWarnings        map[string]struct{}
	forkProbe           *ForkProbe
	// reportedDivergences keeps each divergence to one log line: the
	// snapshot is recomputed on every periodic check.
	reportedDivergences map[string]struct{}

	// reportedScriptRejections does the same for script-failure rejections.
	reportedScriptRejections map[string]struct{}
}

// NewAnalyzer creates an Analyzer with the given config and a fresh Metrics.
func NewAnalyzer(cfg *Config, logger *slog.Logger) *Analyzer {
	return &Analyzer{
		cfg:             cfg,
		metrics:         NewMetrics(),
		files:           make(map[string]*fileState),
		filesByIdentity: make(map[string]*fileState),
		logger:          logger,
		setupComplete:   SetupComplete,
		ingestion: ingestionStats{
			nodeFiles:    make(map[string]struct{}),
			nodeReadable: make(map[string]struct{}),
		},
		walkWarnings: make(map[string]struct{}),
		forkProbe: NewForkProbe(
			cfg.MaxForkDepth,
			assertionSink{always: Always, sometimes: Sometimes},
		),
	}
}

// Run executes the analysis loop until ctx is cancelled.
//
// It first waits for cfg.InitialWait, signals SetupComplete, then polls
// every cfg.CheckInterval.
func (a *Analyzer) Run(ctx context.Context) error {
	a.logger.Info(
		"analysis starting",
		"log_dir", a.cfg.LogDir,
		"initial_wait", a.cfg.InitialWait,
		"check_interval", a.cfg.CheckInterval,
	)

	// Initial wait: give nodes time to start up and produce blocks.
	waitTimer := time.NewTimer(a.cfg.InitialWait)
	defer waitTimer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-waitTimer.C:
	}

	// Signal readiness independently of observed workload. A test run can
	// legitimately have no forged blocks yet, but Antithesis still needs this
	// lifecycle event before it will begin fault injection.
	a.signalSetupComplete()
	a.logger.Info("initial wait complete; beginning analysis loop")

	ticker := time.NewTicker(a.cfg.CheckInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			a.check()
		}
	}
}

// check performs one analysis pass: reads new log lines, feeds them to
// metrics, then evaluates and reports all assertions.
func (a *Analyzer) check() {
	a.readNewLines()
	snap := a.metrics.Snapshot()
	a.reportObservability(snap)
	// The fork probe holds this pass's chain events until Report replays
	// them, and the sync-lag line reads its measured depth.
	a.forkProbe.Report()
	a.reportSafetyAssertions(&snap)
	if a.ingestion.nodeEvents > 0 {
		a.reportLivenessAssertions(&snap)
	}
	a.reportReachable(&snap)
	a.reportDivergence(&snap)
	a.reportApps(&snap)
}

func (a *Analyzer) reportObservability(snap MetricsSnapshot) {
	Always(
		len(a.ingestion.nodeReadable) > 0,
		"node-log-observability",
		map[string]interface{}{
			"node_files":          len(a.ingestion.nodeFiles),
			"readable_node_files": len(a.ingestion.nodeReadable),
			"node_log_bytes":      a.ingestion.nodeBytes,
			"node_events":         a.ingestion.nodeEvents,
			"open_failures":       a.ingestion.openFailures,
			"forged_blocks":       snap.TotalBlocksForged,
			"txpump_readable":     a.ingestion.txpumpReadable,
			"txpump_events":       a.ingestion.txpumpEvents,
			"mempool_events":      snap.MempoolTxCount,
		},
	)
	if a.ingestion.nodeEvents == 0 && !a.observabilityWarned {
		a.logger.Warn(
			"no node log events ingested; workload assertions are pending",
			"node_files",
			len(a.ingestion.nodeFiles),
			"readable_node_files",
			len(a.ingestion.nodeReadable),
			"node_log_bytes",
			a.ingestion.nodeBytes,
			"open_failures",
			a.ingestion.openFailures,
		)
		a.observabilityWarned = true
	}
}

// signalSetupComplete emits the Antithesis readiness event once per analyzer.
func (a *Analyzer) signalSetupComplete() {
	if a.setupDone {
		return
	}
	a.setupComplete()
	a.logger.Info("setup complete signaled")
	a.setupDone = true
}

// readNewLines discovers node and txpump logs anywhere below cfg.LogDir,
// including numbered rotations, then reads new complete lines.
func (a *Analyzer) readNewLines() {
	// Shared volumes may expose logs in a subdirectory and loggers may leave
	// numbered rotations behind. Walk the volume and select only known names.
	currentNodeFiles := make(map[string]struct{})
	currentReadable := make(map[string]struct{})
	a.ingestion.txpumpReadable = false
	type logFile struct{ path, role, nodeID string }
	var logFiles []logFile
	_ = filepath.WalkDir(
		a.cfg.LogDir,
		func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				if _, warned := a.walkWarnings[path]; !warned {
					a.logger.Warn(
						"cannot inspect log path",
						"path",
						path,
						"err",
						walkErr,
					)
					a.walkWarnings[path] = struct{}{}
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			role, nodeID, ok := logRole(path)
			if !ok {
				return nil
			}
			if role == "node" {
				currentNodeFiles[path] = struct{}{}
			}
			logFiles = append(
				logFiles,
				logFile{path: path, role: role, nodeID: nodeID},
			)
			return nil
		},
	)
	// Process older rotations first so event order follows the log chronology.
	sort.Slice(logFiles, func(i, j int) bool {
		if logFiles[i].nodeID != logFiles[j].nodeID {
			return logFiles[i].nodeID < logFiles[j].nodeID
		}
		iAge := rotatedLogAge(logFiles[i].path)
		jAge := rotatedLogAge(logFiles[j].path)
		if iAge != jAge {
			return iAge > jAge
		}
		return logFiles[i].path < logFiles[j].path
	})
	for _, logFile := range logFiles {
		if a.readFile(logFile.path, logFile.role, logFile.nodeID) {
			if logFile.role == "node" {
				currentReadable[logFile.path] = struct{}{}
			} else {
				a.ingestion.txpumpReadable = true
			}
		}
	}
	a.ingestion.nodeFiles = currentNodeFiles
	a.ingestion.nodeReadable = currentReadable
}

// readFile reads new lines from a single log file starting from the last
// known offset.
func (a *Analyzer) readFile(path, role, nodeID string) bool {
	state, ok := a.files[path]
	//nolint:gosec // log file path derived from config, not user input
	f, err := os.Open(path)
	if err != nil {
		a.ingestion.openFailures++
		if state == nil {
			state = &fileState{path: path, nodeID: nodeID}
			a.files[path] = state
		}
		if !state.warned {
			a.logger.Warn("cannot read log file", "path", path, "err", err)
			state.warned = true
		}
		return false
	}
	defer f.Close() //nolint:errcheck // read-only open
	info, err := f.Stat()
	identity := fileIdentity(info)
	if ok && state != nil && state.identity != "" && state.identity != identity {
		state = nil
	}
	if identity != "" {
		if saved := a.filesByIdentity[identity]; saved != nil {
			state = saved
		}
	}
	if state == nil {
		state = &fileState{path: path, nodeID: nodeID}
	}
	if identity != "" {
		state.identity = identity
		a.filesByIdentity[identity] = state
	}
	state.path = path
	state.nodeID = nodeID
	a.files[path] = state
	state.warned = false

	// Detect a log truncated or rewritten in place (e.g. a logger restarting
	// with O_TRUNC) and read it again from the start. Modification time is
	// not evidence: a restarting entrypoint touches its log before appending,
	// and replaying the unchanged content would count every event twice.
	if state.offset > 0 && ((err == nil && info.Size() < state.offset) ||
		!equalHash(state.consumed, readConsumed(f, state.offset))) {
		a.logger.Info("log file truncated, resetting offset", "path", path)
		state.offset = 0
		if role == "node" {
			a.forkProbe.NodeRestarted(state.nodeID)
		}
	}

	if state.offset > 0 {
		if _, seekErr := f.Seek(state.offset, io.SeekStart); seekErr != nil {
			a.logger.Warn(
				"seek failed, resetting offset",
				"path", path,
				"err", seekErr,
			)
			state.offset = 0
		}
	}

	// Fix 2: use bufio.Reader + ReadString so we track exact byte positions
	// instead of relying on f.Seek(0, io.SeekCurrent) after a buffered
	// scanner (which would return the buffered read position, not the last
	// complete line position).
	reader := bufio.NewReader(f)
	var bytesRead int64
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			// Only count bytes for lines that end with '\n'. If
			// ReadString returned a partial line at EOF (no trailing
			// newline), skip counting those bytes so the partial
			// fragment will be re-read on the next pass when the
			// line is complete.
			if readErr != nil && !strings.HasSuffix(line, "\n") {
				break
			}
			bytesRead += int64(len(line))
			line = strings.TrimRight(line, "\n\r")
			if role == "node" {
				a.forkProbe.Observe(state.nodeID, line)
			}
			ev := ParseLogLine(line)
			if ev != nil {
				ev.NodeID = state.nodeID
				a.metrics.RecordEvent(ev)
				if role == "node" {
					a.ingestion.nodeEvents++
				} else {
					a.ingestion.txpumpEvents++
				}
			}
		}
		if readErr != nil {
			break // EOF or I/O error
		}
	}
	state.offset += bytesRead
	state.consumed = readConsumed(f, state.offset)
	if role == "node" {
		a.ingestion.nodeBytes += bytesRead
	}
	return true
}

// readConsumed returns a SHA-256 digest of all bytes in f before offset.
func readConsumed(f *os.File, offset int64) []byte {
	if offset <= 0 {
		return nil
	}
	hash := sha256.New()
	n, err := io.CopyN(hash, io.NewSectionReader(f, 0, offset), offset)
	if err != nil || n != offset {
		return nil
	}
	return hash.Sum(nil)
}

func equalHash(a, b []byte) bool {
	if len(a) != sha256.Size || len(b) != sha256.Size {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func fileIdentity(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino)
}

func rotatedLogAge(path string) int {
	base := filepath.Base(path)
	marker := strings.LastIndex(base, ".log.")
	if marker < 0 {
		return 0
	}
	age, err := strconv.Atoi(base[marker+len(".log."):])
	if err != nil || age < 1 {
		return 0
	}
	return age
}

// reportSafetyAssertions evaluates safety properties and fires assertions.
func (a *Analyzer) reportSafetyAssertions(snap *MetricsSnapshot) {
	// Safety 1: No equivocations (same node, same slot, different block hash).
	noEquivocations := len(snap.Equivocations) == 0
	Always(noEquivocations, "no-equivocations", map[string]interface{}{
		"equivocation_count": len(snap.Equivocations),
	})
	if !noEquivocations {
		for _, eq := range snap.Equivocations {
			a.logger.Error(
				"equivocation detected",
				"node_id", eq.NodeID,
				"slot", eq.Slot,
				"hash_a", eq.HashA,
				"hash_b", eq.HashB,
			)
		}
	}

	// Safety 2: Slot monotonicity — no slot went backward per node.
	noRegressions := len(snap.SlotRegressions) == 0
	Always(noRegressions, "slot-monotonicity", map[string]interface{}{
		"regression_count": len(snap.SlotRegressions),
	})

	if snap.TotalBlocksForged >= a.cfg.MinBlocksSample &&
		len(snap.ChainTipByNode) >= 2 {
		if minTip, maxTip, ok := chainTipRange(snap.ChainTipByNode); ok {
			lag := maxTip - minTip
			maxForkDepth := uint64(0)
			if a.cfg.MaxForkDepth > 0 {
				maxForkDepth = uint64(a.cfg.MaxForkDepth)
			}
			Sometimes(
				lag <= maxForkDepth,
				"chain-tip-lag",
				map[string]interface{}{
					"min_tip":        minTip,
					"max_tip":        maxTip,
					"lag":            lag,
					"max_fork_depth": a.cfg.MaxForkDepth,
					"lagging_nodes":  laggingNodes(snap.ChainTipByNode),
				},
			)
			Sometimes(
				lag <= 2*a.cfg.EpochLength,
				"chain-convergence",
				map[string]interface{}{
					"min_tip":                 minTip,
					"max_tip":                 maxTip,
					"lag":                     lag,
					"convergence_bound_slots": 2 * a.cfg.EpochLength,
				},
			)
			a.logger.Info("sync-lag",
				"min_tip", minTip,
				"max_tip", maxTip,
				"lag", lag,
				"max_fork_depth", a.cfg.MaxForkDepth,
				"lagging_nodes", laggingNodes(snap.ChainTipByNode),
				"tip_by_node", snap.ChainTipByNode,
				"measured_fork_depth", a.forkProbe.DepthSummary(),
			)
		}
	}

	// A successful txpump submission must not be emitted more than once. This
	// catches wallet reconciliation bugs that can double-spend an input after
	// a restart or rollback.
	Always(
		snap.DuplicateSubmissions == 0,
		"utxo-submission-uniqueness",
		map[string]interface{}{
			"duplicate_submissions":  snap.DuplicateSubmissions,
			"submitted_transactions": len(snap.SubmittedTxIDs),
		},
	)

	// Confirmed removals are emitted by the node only after block inclusion.
	// Keep this as progress because node and txpump logs are ingested
	// independently and can arrive in either order.
	if len(snap.SubmittedTxIDs) > 0 {
		Sometimes(
			snap.ConfirmedSubmittedTxCount > 0,
			"mempool-recovery",
			map[string]interface{}{
				"submitted_transactions":           len(snap.SubmittedTxIDs),
				"confirmed_submitted_transactions": snap.ConfirmedSubmittedTxCount,
			},
		)
	}

	// Chain quality: once enough blocks exist, production is sometimes
	// spread so that no pool holds more than 60% of forged blocks (every
	// configured pool is checked, including ones that forged nothing). This
	// is not a safety invariant: every pool is honest, and while fault
	// injection pauses, partitions or slows the other pools, one producer
	// legitimately forges most blocks.
	if snap.TotalBlocksForged >= a.cfg.MinBlocksSample {
		for i := 1; i <= a.cfg.Pools; i++ {
			nodeID := fmt.Sprintf("p%d", i)
			count := snap.BlocksByNode[nodeID]
			share := float64(count) / float64(snap.TotalBlocksForged)
			Sometimes(share <= 0.6, "chain-quality-"+nodeID, map[string]interface{}{
				"node_id":     nodeID,
				"share":       share,
				"block_count": count,
			})
		}
	}
}

// reportLivenessAssertions evaluates liveness properties and fires assertions.
func (a *Analyzer) reportLivenessAssertions(snap *MetricsSnapshot) {
	// Liveness 1: At least one block has been produced per pool.
	for i := 1; i <= a.cfg.Pools; i++ {
		nodeID := fmt.Sprintf("p%d", i)
		count := snap.BlocksByNode[nodeID]
		Sometimes(count > 0, "pool-produced-block-"+nodeID, map[string]interface{}{
			"node_id":     nodeID,
			"block_count": count,
		})
	}

	// Liveness 2: Chain growth — total forged block count is increasing.
	// "Sometimes" is the right predicate: we just want to see growth at some
	// point.
	Sometimes(
		snap.TotalBlocksForged > 0,
		"chain-growth",
		map[string]interface{}{
			"total_blocks_forged": snap.TotalBlocksForged,
		},
	)

	// Liveness 3: Mempool activity — at least one transaction has been added.
	Sometimes(
		snap.MempoolTxCount > 0,
		"mempool-activity",
		map[string]interface{}{
			"mempool_tx_count": snap.MempoolTxCount,
		},
	)

	// Liveness 4: Epoch boundary crossed — once MinBlocksSample blocks have
	// been seen we expect at least one epoch transition (epoch > 0).
	if snap.TotalBlocksForged >= a.cfg.MinBlocksSample {
		maxSlot := globalMaxSlot(snap.MaxSlotByNode)
		currentEpoch := maxSlot / a.cfg.EpochLength
		Sometimes(
			currentEpoch > 0,
			"epoch-boundary-crossed",
			map[string]interface{}{
				"max_slot":      maxSlot,
				"current_epoch": currentEpoch,
			},
		)
	}

	// Liveness 5: Delegations processed (from txpump.log).
	Sometimes(
		snap.DelegationsProcessed > 0,
		"delegations-processed",
		map[string]interface{}{
			"delegations_processed": snap.DelegationsProcessed,
		},
	)

	// Liveness 6: Governance actions processed (from txpump.log).
	Sometimes(
		snap.GovernanceProcessed > 0,
		"governance-processed",
		map[string]interface{}{
			"governance_processed": snap.GovernanceProcessed,
		},
	)
}

// reportDivergence reports cross-implementation disagreement over the same
// transactions, plus per-type and per-user workload outcomes. State-dependent
// rejections are logged separately and never fail the assertion.
func (a *Analyzer) reportDivergence(snap *MetricsSnapshot) {
	Always(
		len(snap.Divergences) == 0,
		"no-cross-implementation-divergence",
		map[string]interface{}{
			"divergences":         len(snap.Divergences),
			"expected_rejections": len(snap.ExpectedRejections),
		},
	)
	for _, d := range snap.Divergences {
		if a.reportedDivergences == nil {
			a.reportedDivergences = make(map[string]struct{})
		}
		if _, done := a.reportedDivergences[d.TxID]; done {
			continue
		}
		a.reportedDivergences[d.TxID] = struct{}{}
		a.logger.Error(
			"cross-implementation divergence",
			"tx_id", d.TxID,
			"accepted_by", d.AcceptedBy,
			"rejected_by", d.RejectedBy,
			"reason", d.Reason,
		)
	}
	for _, r := range snap.ExpectedRejections {
		a.logger.Debug(
			"expected state-dependent rejection",
			"tx_id", r.TxID,
			"impl", r.Impl,
			"reason", r.Reason,
		)
	}
	if len(snap.SubmittedByType)+len(snap.RejectedByType) > 0 {
		a.logger.Info(
			"workload outcomes",
			"submitted_by_type", snap.SubmittedByType,
			"rejected_by_type", snap.RejectedByType,
			"submitted_by_user", snap.SubmittedByUser,
			"rejected_by_user", snap.RejectedByUser,
		)
	}
}

// reportReachable fires Reachable markers for important code paths.
func (a *Analyzer) reportReachable(snap *MetricsSnapshot) {
	if snap.TotalBlocksForged > 0 {
		Reachable("block-forged", map[string]interface{}{
			"total_blocks_forged": snap.TotalBlocksForged,
		})
	}
	if snap.MempoolTxCount > 0 {
		Reachable("mempool-tx-added", map[string]interface{}{
			"mempool_tx_count": snap.MempoolTxCount,
		})
	}
	if len(snap.ChainTipByNode) > 0 {
		Reachable("chain-tip-advanced", map[string]interface{}{
			"node_count": len(snap.ChainTipByNode),
		})
	}
	if len(snap.BlocksByNode) > 1 {
		Reachable("multiple-pools-producing", map[string]interface{}{
			"producing_pools": len(snap.BlocksByNode),
		})
	}
	if snap.PlutusProcessed > 0 {
		Reachable("plutus-tx-submitted", map[string]interface{}{
			"plutus_processed": snap.PlutusProcessed,
		})
	}
}

// nodeIDFromPath extracts a node identifier from a log file path.
// For example "/logs/p1.log" returns "p1".
func nodeIDFromPath(path string) string {
	base := filepath.Base(path)
	if match := nodeLogName.FindStringSubmatch(base); len(match) > 1 {
		return "p" + match[1]
	}
	return base
}

func logRole(path string) (role, nodeID string, ok bool) {
	base := filepath.Base(path)
	if strings.HasPrefix(base, "txpump.log") {
		return "txpump", "txpump", true
	}
	if nodeID := nodeIDFromPath(path); nodeID != base {
		return "node", nodeID, true
	}
	return "", "", false
}

// chainTipRange returns the minimum and maximum values in the map.
func chainTipRange(tips map[string]uint64) (min, max uint64, ok bool) {
	first := true
	for _, v := range tips {
		if first || v < min {
			min = v
		}
		if first || v > max {
			max = v
		}
		first = false
	}
	return min, max, !first
}

// laggingNodes returns the nodes at the lowest tip, in name order. It returns
// nil when every node agrees on the tip.
func laggingNodes(tips map[string]uint64) []string {
	minTip, maxTip, ok := chainTipRange(tips)
	if !ok || minTip == maxTip {
		return nil
	}
	var nodes []string
	for node, tip := range tips {
		if tip == minTip {
			nodes = append(nodes, node)
		}
	}
	sort.Strings(nodes)
	return nodes
}

// globalMaxSlot returns the largest slot across all nodes.
func globalMaxSlot(maxByNode map[string]uint64) uint64 {
	var m uint64
	for _, v := range maxByNode {
		if v > m {
			m = v
		}
	}
	return m
}
