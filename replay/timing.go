package main

import (
 "context"
 "encoding/json"
 "fmt"
 "os"
 "os/signal"
 "syscall"
 "path/filepath"
 "time"
 "go.uber.org/zap"
 "github.com/zzet/gortex/internal/config"
 "github.com/zzet/gortex/internal/graph/store_sqlite"
 "github.com/zzet/gortex/internal/indexer"
 "github.com/zzet/gortex/internal/parser"
 "github.com/zzet/gortex/internal/parser/languages"
)
// Embedding preserves the complete concrete store method set. Only observe the
// existing calls; never open a window ourselves or change their order.
type observedStore struct { *store_sqlite.Store; Begins int; Flushes int }
func (s *observedStore) BeginBulkLoad(){s.Begins++;s.Store.BeginBulkLoad()}
func (s *observedStore) FlushBulk()error{s.Flushes++;return s.Store.FlushBulk()}
func run()error{
 if len(os.Args)==2 && os.Args[1]=="--help" {fmt.Println("Uninstrumented standalone corpus output-dir; 1800s context; no profiles/overlay/stage instrumentation");return nil}
 if len(os.Args)!=3{return fmt.Errorf("usage: standalone corpus output-dir")}
 corpus,out:=os.Args[1],os.Args[2]
 logger,err:=zap.NewProduction();if err!=nil{return err}
 start:=time.Now()
 st,err:=store_sqlite.Open(filepath.Join(out,"store.db"));if err!=nil{return err}
 observed:=&observedStore{Store:st}
 registry:=parser.NewRegistry();languages.RegisterAll(registry)
 cfg:=config.Default().Index
 idx:=indexer.New(observed,registry,cfg,logger)
 parent,stop:=signal.NotifyContext(context.Background(),os.Interrupt,syscall.SIGTERM);defer stop()
 ctx,cancel:=context.WithTimeout(parent,1800*time.Second);defer cancel()
 indexStart:=time.Now();result,indexErr:=idx.IndexCtx(ctx,corpus);indexElapsed:=time.Since(indexStart).Seconds()
 sizes:=map[string]int64{}
 for _,suffix:=range []string{"","-wal"}{if s,e:=os.Stat(filepath.Join(out,"store.db"+suffix));e==nil{sizes["store.db"+suffix]=s.Size()}}
 nodes,edges:=st.NodeCount(),st.EdgeCount()
 idx.Close();closeErr:=st.Close()
 _=logger.Sync()
 report:=map[string]any{"index_result":result,"index_error":fmt.Sprint(indexErr),"store_close_error":fmt.Sprint(closeErr),"index_seconds":indexElapsed,"through_store_close_seconds":time.Since(start).Seconds(),"begin_calls":observed.Begins,"flush_calls":observed.Flushes,"nodes":nodes,"edges":edges,"post_index_pre_close_sizes":sizes,"complete":indexErr==nil&&closeErr==nil,"scope":"standalone IndexCtx + store close, no daemon readiness/enrichment claim","index_config":cfg}
 data,err:=json.MarshalIndent(report,"","  ");if err!=nil{return err}
 if err=os.WriteFile(filepath.Join(out,"standalone.json"),data,0600);err!=nil{return err}
 fmt.Println("MEASUREMENT_STORE_CLOSED",indexErr==nil&&closeErr==nil)
 if indexErr!=nil{return indexErr};return closeErr
}
func main(){if err:=run();err!=nil{fmt.Fprintln(os.Stderr,err);os.Exit(1)}}
