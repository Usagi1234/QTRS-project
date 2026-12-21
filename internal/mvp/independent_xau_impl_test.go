package mvp
import (
 "context"
 "encoding/json"
 "net/http"
 "net/http/httptest"
 "os"
 "qtrs/internal/demo"
 "qtrs/internal/market"
 "errors"
 "strings"
 "testing"
 "time"
 "github.com/jackc/pgx/v5"
)

func TestIndependentXAUAbsentFeedStillClosesAtDeadline(t *testing.T) {
 ctx:=context.Background();l,err:=NewLoopback(loopbackConfig(t),ScenarioNominal,ActionLong,loopbackAt);if err!=nil{t.Fatal(err)}
 if err=l.Prepare(ctx,true);err!=nil{t.Fatal(err)};if _,err=l.Runtime.Step(ctx);err!=nil{t.Fatal(err)}
 r:=l.Runtime;r.episode.FirstProvenFillUTC=r.now().Add(-225*time.Minute)
 r.feed.mu.Lock();r.feed.bars=nil;r.feed.rest=NewFixtureBars(nil);r.feed.mu.Unlock()
 rep,err:=r.Step(ctx);if err!=nil||!strings.Contains(rep.Detail,"closeout"){t.Fatalf("deadline depends on unavailable market: %v %+v",err,rep)}
}

func TestIndependentXAUSQLMissingEpisodeCannotMeanKnownEmpty(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
 db,err:=NewRollbackFixtureStore(tx,"independent-xau");if err!=nil{t.Fatal(err)}
 at:=fixedNow.Add(-5*time.Hour)
 if err=db.OpenSession(ctx,"crash-session",at,"independent-xau");err!=nil{t.Fatal(err)}
 in:=Intent{IntentID:"crash-intent",SessionID:"crash-session",ClientOrderID:"crash-entry",Symbol:"XAUUSDT",Side:SideLong,BaseQty:.014,ReferencePx:3734.86,StopPrice:3697.51,TakeProfit:3790,CreatedUTC:at}
 if err=db.CommitIntent(ctx,in);err!=nil{t.Fatal(err)}
 if err=db.RecordSubmission(ctx,in.IntentID,in.ClientOrderID,at);err!=nil{t.Fatal(err)}
 if err=db.RecordAcknowledgement(ctx,in.ClientOrderID,OrderAck{OrderID:818,FilledBaseQty:.014,AvgPrice:3734.86,Status:"FILLED"},at);err!=nil{t.Fatal(err)}
 if err=db.RecordFill(ctx,in.SessionID,VenueFill{TradeID:901,OrderID:818,ClientOrderID:in.ClientOrderID,Symbol:in.Symbol,Side:"BUY",Price:3734.86,BaseQty:.014,CommissionAsset:"USDT",AtUTC:at});err!=nil{t.Fatal(err)}
 state,err:=db.Recover(ctx);if err!=nil{t.Fatal(err)}
 t.Logf("recovered: episode=%+v unresolved=%d note=%s",state.Episode,len(state.UnresolvedIntents),state.EpisodeNote)
 if !state.Episode.Active&&state.Episode.Known {t.Fatal("filled acknowledged entry before OpenEpisode is incorrectly recovered as known-empty episode; holding deadline disappears")}
 })
}

func TestIndependentXAUSQLOrphanDoesNotDisableOwnSafety(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
 db,err:=NewRollbackFixtureStore(tx,"independent-xau");if err!=nil{t.Fatal(err)}
 l,err:=NewLoopback(loopbackConfig(t),ScenarioNominal,ActionLong,loopbackAt);if err!=nil{t.Fatal(err)}
 if err=l.Prepare(ctx,true);err!=nil{t.Fatal(err)};if _,err=l.Runtime.Step(ctx);err!=nil{t.Fatal(err)}
 if l.Runtime.eng.Exposure().FilledBaseQty<=0{t.Fatal("missing own exposure")}
 if err=db.recordOrderEvent(ctx,"","unidentified-exit","EXIT_ACK_UNKNOWN","UNKNOWN",nil,nil,fixedNow);err!=nil{t.Fatal(err)}
 l.Runtime.run.db=db
 prep:=l.Runtime.Prepare(ctx,Prerequisites{},Health{DatabaseAvailable:true,AIAvailable:true})
 _,step:=l.Runtime.Step(ctx)
 t.Logf("prepare=%v step=%v ownFilled=%v ownCovered=%v",prep,step,l.Runtime.eng.Exposure().FilledBaseQty,l.Runtime.eng.Exposure().Protection.CoveredBaseQty)
 if errors.Is(step,ErrConfigInvalid){t.Fatal("an unrelated unidentified operation disables all Step safety/management for already verified run-owned XAU exposure")}
 })
}

func TestIndependentXAUPublicFundingIsNotExecutionEvidence(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);defer h.stop();now:=h.now()
 src:=&fakePublic{funding:[]market.FundingEvent{
 {Symbol:"XAUUSDT",ContractType:market.ActiveContractType(),Environment:market.EnvironmentProductionPublic,SourceKind:market.SourceRESTPublic,Settlement:market.FundingSettled,FundingTime:now.Add(-9*time.Hour),FundingRate:mdec(t,"0")},
 {Symbol:"XAUUSDT",ContractType:market.ActiveContractType(),Environment:market.EnvironmentProductionPublic,SourceKind:market.SourceRESTPublic,Settlement:market.FundingSettled,FundingTime:now.Add(-time.Hour),FundingRate:mdec(t,"0")},
 }}
 pub,err:=NewPublicBars(src,"XAUUSDT","15m",h.now);if err!=nil{t.Fatal(err)}
 h.svc.Process.funding=pub
 in,err:=h.svc.Process.capitalInputs(context.Background());if err!=nil{t.Fatal(err)}
 t.Logf("Demo execution schedule was never read, public-only result: read=%v label=%s next=%v",in.Funding.ReadOK,in.Funding.Label,in.Funding.NextSettlementsUTC)
 if in.Funding.ReadOK{t.Fatal("production public settlement grid satisfies Demo execution funding admission without Demo evidence")}
}

func TestIndependentXAUBalanceFreshnessIsReceiptTimeNotAccountUpdateTime(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);defer h.stop()
 proxy:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  if r.URL.Path==demo.PathAccountV3||r.URL.Path==demo.PathAccountV2 {
   rr:=httptest.NewRecorder();h.svc.Venue.serve(rr,r)
   if rr.Code!=200{w.WriteHeader(rr.Code);_,_=w.Write(rr.Body.Bytes());return}
   var obj map[string]any;if err:=json.Unmarshal(rr.Body.Bytes(),&obj);err!=nil{t.Error(err);return};obj["updateTime"]=0
   w.Header().Set("Content-Type","application/json");_=json.NewEncoder(w).Encode(obj);return
  };h.svc.Venue.serve(w,r)
 }));defer proxy.Close()
 client,err:=demo.NewSyntheticLoopbackClient(proxy.URL);if err!=nil{t.Fatal(err)}
 if _,_,err=client.SyncClock(context.Background());err!=nil{t.Fatal(err)}
 h.svc.Process.client=client
 _,err=h.svc.Process.capitalInputs(context.Background())
 if err!=nil{t.Fatalf("fresh successful signed balance read is refused because account updateTime is zero, not because response is stale: %v",err)}
}

func TestIndependentXAUMarketDraftMustNotCommitMigratorTransaction(t *testing.T) {
 raw,err:=os.ReadFile("../../migrations/drafts/0006_tradfi_asset_draft.sql");if err!=nil{t.Fatal(err)}
 for _,line:=range strings.Split(string(raw),"\n") {
  s:=strings.ToUpper(strings.TrimSpace(line));if s=="BEGIN;"||s=="COMMIT;"{t.Errorf("future directory migrator owns its transaction; raw draft carries %s and rollback test removes it instead of testing actual apply bytes",s)}
 }
}
