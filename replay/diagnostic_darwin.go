package main

/*
#include <libproc.h>
#include <unistd.h>
static int snapshot(unsigned long long *physical, unsigned long long *logical) {
 struct rusage_info_v4 u={0};
 int status=proc_pid_rusage(getpid(),RUSAGE_INFO_V4,(rusage_info_t*)&u);
 *physical=u.ri_diskio_byteswritten; *logical=u.ri_logical_writes;
 return status;
}
*/
import "C"

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"syscall"
	"time"
)

// Embedding preserves the complete concrete store method set. Only observe the
// existing calls; never open a window ourselves or change their order.
// DIAGNOSTIC ONLY. Never include these runs in uninstrumented timing medians.
type observedStore struct {
	*store_sqlite.Store
	Begins  int
	Flushes int
	Windows []windowObservation
	active  *windowObservation
}

func (s *observedStore) BeginBulkLoad() {
	s.Begins++
	prior := s.Store.BulkLoadWindow()
	nested := s.active != nil
	if nested {
		s.active.Owned = false
		s.active.Reason = "nested request; ambiguous ownership"
	}
	before := takePhysicalSnapshot()
	s.Store.BeginBulkLoad()
	opened := s.Store.BulkLoadWindow()
	if nested {
		return
	}
	s.active = &windowObservation{Before: before, BeforeOwner: prior, OpenOwner: opened, Owned: prior == "none" && opened == "cold", Reason: "window not successfully completed"}
}
func (s *observedStore) FlushBulk() error {
	s.Flushes++
	err := s.Store.FlushBulk()
	after := takePhysicalSnapshot()
	closed := s.Store.BulkLoadWindow()
	if s.active == nil {
		s.Windows = append(s.Windows, windowObservation{After: after, ClosedOwner: closed, Reason: "no observed owned begin"})
		return err
	}
	row := s.active
	s.active = nil
	row.After = after
	row.ClosedOwner = closed
	row.Complete = row.Owned && err == nil && closed == "none" && row.Before.Status == 0 && after.Status == 0 && after.Physical >= row.Before.Physical
	if row.Complete {
		delta := after.Physical - row.Before.Physical
		row.PhysicalDelta = &delta
		row.Reason = "process writes accounted between snapshots; not exclusive or device writes"
	} else {
		row.Reason = "N/A: ownership, completion, meter or counter validation failed"
	}
	s.Windows = append(s.Windows, *row)
	return err
}
func run() error {
	if len(os.Args) == 3 && os.Args[1] == "--diagnostic-selfcheck" {
		return diagnosticSelfcheck(os.Args[2])
	}
	if len(os.Args) == 2 && os.Args[1] == "--help" {
		fmt.Println("DIAGNOSTIC ONLY standalone corpus output-dir; no timing medians; owned-window OS snapshots")
		return nil
	}
	if len(os.Args) != 3 {
		return fmt.Errorf("usage: standalone corpus output-dir")
	}
	corpus, out := os.Args[1], os.Args[2]
	logger, err := zap.NewProduction()
	if err != nil {
		return err
	}
	start := time.Now()
	st, err := store_sqlite.Open(filepath.Join(out, "store.db"))
	if err != nil {
		return err
	}
	observed := &observedStore{Store: st}
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	cfg := config.Default().Index
	idx := indexer.New(observed, registry, cfg, logger)
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, 1800*time.Second)
	defer cancel()
	indexStart := time.Now()
	result, indexErr := idx.IndexCtx(ctx, corpus)
	indexElapsed := time.Since(indexStart).Seconds()
	sizes := map[string]int64{}
	for _, suffix := range []string{"", "-wal"} {
		if s, e := os.Stat(filepath.Join(out, "store.db"+suffix)); e == nil {
			sizes["store.db"+suffix] = s.Size()
		}
	}
	nodes, edges := st.NodeCount(), st.EdgeCount()
	idx.Close()
	closeErr := st.Close()
	_ = logger.Sync()
	resultFields := map[string]any{}
	resultJSON, _ := json.Marshal(result)
	_ = json.Unmarshal(resultJSON, &resultFields)
	windowRunSucceeded := indexErr == nil && closeErr == nil && result != nil && resultFields["cold_completion_pending"] != true && resultFields["resolution_write_refused"] != true
	if !windowRunSucceeded {
		for i := range observed.Windows {
			observed.Windows[i].Complete = false
			observed.Windows[i].PhysicalDelta = nil
			observed.Windows[i].Reason = "N/A: overall run incomplete or refused"
		}
	}
	report := map[string]any{"diagnostic_only": true, "window_observations": observed.Windows, "window_pending": observed.active, "window_scope": "N/A if no owned successfully completed window; delta is process writes accounted between snapshots, not exact exclusive/device writes", "index_result": result, "index_error": fmt.Sprint(indexErr), "store_close_error": fmt.Sprint(closeErr), "index_seconds": indexElapsed, "through_store_close_seconds": time.Since(start).Seconds(), "begin_calls": observed.Begins, "flush_calls": observed.Flushes, "nodes": nodes, "edges": edges, "post_index_pre_close_sizes": sizes, "complete": indexErr == nil && closeErr == nil, "scope": "standalone IndexCtx + store close, no daemon readiness/enrichment claim", "index_config": cfg}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(out, "standalone.json"), data, 0600); err != nil {
		return err
	}
	fmt.Println("MEASUREMENT_STORE_CLOSED", indexErr == nil && closeErr == nil)
	if indexErr != nil {
		return indexErr
	}
	return closeErr
}
func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

var diagnosticEpoch = time.Now()

type physicalSnapshot struct {
	Status     int    `json:"status"`
	Physical   uint64 `json:"physical_bytes"`
	Logical    uint64 `json:"logical_bytes"`
	WallBefore int64  `json:"wall_before_ns"`
	WallAfter  int64  `json:"wall_after_ns"`
	MonoBefore int64  `json:"monotonic_before_ns"`
	MonoAfter  int64  `json:"monotonic_after_ns"`
}

func takePhysicalSnapshot() physicalSnapshot {
	var p, l C.ulonglong
	before := time.Now()
	status := C.snapshot(&p, &l)
	after := time.Now()
	return physicalSnapshot{Status: int(status), Physical: uint64(p), Logical: uint64(l), WallBefore: before.UnixNano(), WallAfter: after.UnixNano(), MonoBefore: before.Sub(diagnosticEpoch).Nanoseconds(), MonoAfter: after.Sub(diagnosticEpoch).Nanoseconds()}
}

type windowObservation struct {
	Before        physicalSnapshot `json:"before"`
	After         physicalSnapshot `json:"after"`
	BeforeOwner   string           `json:"before_owner"`
	OpenOwner     string           `json:"open_owner"`
	ClosedOwner   string           `json:"closed_owner"`
	Owned         bool             `json:"owned"`
	Complete      bool             `json:"complete"`
	PhysicalDelta *uint64          `json:"process_writes_accounted_between_snapshots"`
	Reason        string           `json:"reason"`
}

func diagnosticSelfcheck(out string) error {
	if err := os.Mkdir(out, 0700); err != nil {
		return err
	}
	reports := map[string]any{}
	// Embedding must expose every store method with the same argument/result types.
	base := reflect.TypeOf((*store_sqlite.Store)(nil))
	wrapped := reflect.TypeOf((*observedStore)(nil))
	for i := 0; i < base.NumMethod(); i++ {
		m := base.Method(i)
		w, ok := wrapped.MethodByName(m.Name)
		if !ok {
			return fmt.Errorf("missing method %s", m.Name)
		}
		if m.Type.NumIn() != w.Type.NumIn() || m.Type.NumOut() != w.Type.NumOut() {
			return fmt.Errorf("signature %s", m.Name)
		}
		for j := 1; j < m.Type.NumIn(); j++ {
			if m.Type.In(j) != w.Type.In(j) {
				return fmt.Errorf("input %s", m.Name)
			}
		}
		for j := 0; j < m.Type.NumOut(); j++ {
			if m.Type.Out(j) != w.Type.Out(j) {
				return fmt.Errorf("output %s", m.Name)
			}
		}
	}
	reports["preserved_exported_store_methods"] = base.NumMethod()
	for _, mode := range []string{"owned", "coordinated_noop", "failure"} {
		store, err := store_sqlite.Open(filepath.Join(out, mode+".db"))
		if err != nil {
			return err
		}
		observed := &observedStore{Store: store}
		if mode == "coordinated_noop" {
			if !store.BeginCoordinatedBulkLoad() {
				return fmt.Errorf("coordinated begin refused")
			}
		}
		observed.BeginBulkLoad()
		var restore func()
		if mode == "failure" {
			restore = store.SetBulkSealHookForTest(func(string) error { return fmt.Errorf("synthetic seal refusal") })
		}
		err = observed.FlushBulk()
		if restore != nil {
			restore()
		}
		if len(observed.Windows) != 1 {
			return fmt.Errorf("%s observation count", mode)
		}
		row := observed.Windows[0]
		switch mode {
		case "owned":
			if err != nil || !row.Complete || row.PhysicalDelta == nil {
				return fmt.Errorf("owned not measured: %+v error=%v", row, err)
			}
		case "coordinated_noop":
			if err != nil || row.Complete || row.PhysicalDelta != nil || row.OpenOwner != "coordinated_noop" {
				return fmt.Errorf("noop wrongly attributed: %+v", row)
			}
			if err := store.EndCoordinatedBulkLoad(); err != nil {
				return err
			}
		case "failure":
			if err == nil || row.Complete || row.PhysicalDelta != nil {
				return fmt.Errorf("failure wrongly attributed: %+v error=%v", row, err)
			}
			_ = store.FlushBulk()
		}
		reports[mode] = row
		if err := store.Close(); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(reports, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "selfcheck.json"), data, 0600)
}
