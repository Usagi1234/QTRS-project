package mvp

import (
 "context"
 "strings"
 "testing"
 "time"
 "github.com/jackc/pgx/v5"
 "github.com/jackc/pgx/v5/pgconn"
 "qtrs/internal/demo"
)

// extServe's actual Loop calls StartStage THEN DemoProcess.Run. Run calls
// Prepare which explicitly resets the health to STOPPED. Preserve that order.
func TestIndependentExtR3OperatorStartSurvivesActualStartup(t *testing.T) {
 cfg:=newDiscordHarness(t).cfg
 svc,err:=newLoopbackService(cfg,ScenarioNominal,func()time.Time{return loopbackAt})
 if err!=nil {t.Fatal(err)};defer svc.Close()
 b:=trialTest(t);if b.advance("long")!=nil || b.bind(svc.Process)!=nil {t.Fatal("bind")}
 trial:=&ExtTrial{book:b}
 res,err:=trial.StartStage(context.Background(),svc.Process)
 if err!=nil || !res.Accepted {t.Fatalf("pre-Run mechanical start refused: %+v %v",res,err)}
 ctx,cancel:=context.WithCancel(context.Background());defer cancel()
 // Stop Run immediately AFTER observing the first cycle, not before Prepare.
 observedControl:=""
 svc.Runtime.sleep=func(context.Context,time.Duration)error {observedControl=svc.Runtime.eng.Health().ControlState;cancel();return context.Canceled}
 err=svc.Process.Run(ctx,time.Second)
 t.Logf("Run=%v control=%s mutations=%v actions=%v",err,svc.Runtime.eng.Health().ControlState,svc.Venue.Mutations(),svc.Runtime.Actions)
 if observedControl!=ControlStarted {t.Fatalf("the sole operator stage-start was reset before the first loop sleep: control=%s; actual startup sent %d mutations",observedControl,len(svc.Venue.Mutations()))}
}

func TestIndependentExtR3SQLExpiredCloseOutIsReachable(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t);before:=r2VerifyBaseline(t,ctx,pool)
 // Actual pgx connection inside an always-rolled-back transaction; no fake
 // nil transport, no committed write, and no change to the project helper.
 tx,err:=pool.Begin(ctx);if err!=nil {t.Fatal(err)}
 defer tx.Rollback(context.WithoutCancel(ctx))
 b:=trialTest(t);end:=b.until;b.now=func()time.Time{return end.Add(time.Second)}
 db:=&trialSQL{Conn:tx.Conn(),book:b}
 var one int
 err=db.QueryRow(ctx,"SELECT 1").Scan(&one)
 if after:=r2VerifyBaseline(t,ctx,pool);after!=before {t.Fatal("baseline changed")}
 if err!=nil || one!=1 {t.Fatalf("actual counted SQL path refuses within declared close-out grace: one=%d err=%v",one,err)}
}

func TestIndependentExtR3ExpiredGraceCannotSendExit(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);b:=trialTest(t)
 if b.advance("long")!=nil || b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
 h.command("/start");h.stepUntil(3,"protected",filledAndProtected)
 before:=len(h.svc.Venue.Mutations());end:=b.until
 b.now=func()time.Time{return end.Add(trialCloseOutGrace+time.Second)}
 _,err:=h.svc.Process.venue.ClosePosition(context.Background(),SideLong,h.svc.Venue.Position())
 t.Logf("expired exit err=%v mutations=%v counters=%v",err,h.svc.Venue.Mutations(),b.counts)
 if len(h.svc.Venue.Mutations())!=before {t.Fatal("real reducing order was sent after all approved close-out time elapsed")}
}

func TestIndependentExtR3EndpointRestoreUsesDeclaredGrace(t *testing.T) {
 t.Setenv(extTokenEnv,extTokenValue);stub:=newDiscordStub(t,nil);reg,b:=extRegistrar(t,stub,ExtAuthBot)
 // EXT-R5-03: establish the legitimate unset previous endpoint before grace.
 stub.endpoint=""
 if _,e:=reg.SetInteractionsEndpoint(context.Background(),"https://trial.example/interactions",true);e!=nil {t.Fatal(e)}
 end:=b.until;b.now=func()time.Time{return end.Add(time.Second)}
 _,err:=reg.SetInteractionsEndpoint(context.Background(),"",true)
 if err!=nil {t.Fatalf("approved endpoint restoration is unavailable in declared close-out grace: %v methods=%v",err,stub.methods)}
}

func TestIndependentExtR3PongAndReplayUseDeclaredQuota(t *testing.T) {
 h:=newDiscordHarness(t);b:=trialTest(t);h.recv.ctl.trial=b
 h.post(h.ownerBody("quota-1","status"),nil)
 h.post(h.ownerBody("quota-1","status"),nil)
 h.post(`{"type":1}`,nil)
 if b.counts["discord"]!=3 {t.Fatalf("three signed responses including replay/PONG but discord reservations=%d",b.counts["discord"])}
}

func TestIndependentExtR3ConcurrentOperatorCountersAreCurrent(t *testing.T) {
 b:=trialTest(t);other:=resumeTrial(t,b)
 if err:=other.reserveN("discord",108,false);err!=nil {t.Fatal(err)}
 done,why:=b.terminal()
 if !done {t.Fatalf("live terminal predicate misses sibling handle exhaustion: done=%v why=%q counts=%v",done,why,b.counts)}
}

func TestIndependentExtR3SQLRecoverCurrentGuard(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t);before:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  store,err:=NewPGStore(tx,"review-ext-r3");if err!=nil {t.Fatal(err)}
  at:=time.Date(1999,2,2,0,0,0,0,time.UTC)
  if err=store.OpenSession(ctx,"review-ext-r3",at,"review-ext-r3");err!=nil {t.Fatal(err)}
  for _,id:=range []string{"unsubmitted","unknown","resolved","test-not-sent"} {
   in:=Intent{SessionID:"review-ext-r3",IntentID:id,ClientOrderID:"review-ext-r3-"+id,Symbol:"BTCUSDT",Side:SideLong,BaseQty:.001,ReferencePx:60000,StopPrice:59700,TakeProfit:60450,CreatedUTC:at,DecisionNote:"EXT-001 NO WIRE"}
   if err=store.CommitIntent(ctx,in);err!=nil {t.Fatal(err)}
   switch id {case "unknown":err=store.recordOrderEvent(ctx,id,in.ClientOrderID,"ENTRY_ACK_UNKNOWN","UNKNOWN",nil,nil,at)
   case "resolved":err=store.recordOrderEvent(ctx,id,in.ClientOrderID,"ENTRY_ACK","RESOLVED_ABSENT_NO_WIRE",nil,nil,at)
   case "test-not-sent":err=store.recordOrderEvent(ctx,id,in.ClientOrderID,"TEST_NOT_SENT","",nil,nil,at)}
   if err!=nil {t.Fatal(err)}
  }
  state,err:=store.Recover(ctx);if err!=nil {t.Fatal(err)}
  got:=map[string]bool{};for _,u:=range state.UnresolvedIntents {got[u.IntentID]=true;t.Logf("unresolved %s unknown=%v op=%s",u.IntentID,u.UnknownAck,u.Operation)}
  for _,id:=range []string{"unsubmitted","unknown","test-not-sent"}{if !got[id]{t.Fatalf("guard wrongly excluded %s",id)}}
  if got["resolved"] || len(got)!=3 {t.Fatalf("wrong unresolved set: %v",got)}
  if !strings.Contains(state.OpenSessionID,"review-ext-r3") {t.Fatal("open session missing")}
 })
 if after:=r2VerifyBaseline(t,ctx,pool);after!=before {t.Fatal("baseline changed")}
 t.Log("current 0005 + actual Recover SQL validated inside rollback; not committed/crash evidence")
}

// Keep an independent real-wire safety control: a complete absence remains
// idempotent and no send can bypass its recorded family ownership.
func TestIndependentExtR3UnknownIdentityAdversaries(t *testing.T) {
 for _,change:=range []string{"side","qty","family","symbol"} {t.Run(change,func(t *testing.T){
  b:=trialTest(t);if b.advance("long")!=nil {t.Fatal("stage")}
  r:=demo.OrderRequest{Side:"BUY",Type:"MARKET",Quantity:"0.0019",ClientOrderID:"review-r3-entry"}
  if b.place(r)!=nil {t.Fatal("place")}
  o:=demo.OpenOrder{OrderID:1,ClientOrderID:r.ClientOrderID,Symbol:"BTCUSDT",Side:"BUY",OrigQty:r.Quantity,Status:"PARTIALLY_FILLED",ExecutedQty:"0.0009",Type:"MARKET"}
  algo:=false
  switch change{case "side":o.Side="SELL";case "qty":o.OrigQty="0.002";case "symbol":o.Symbol="ETHUSDT";case "family":algo=true}
  if b.checkOrder(o,algo,false)==nil || !b.foreign {t.Fatal("mismatched read adopted")}
 })}
}

type independentExtR3RecordingSpy struct {PGConn; sql []string}
func (s *independentExtR3RecordingSpy) Exec(_ context.Context,q string,_ ...any)(pgconn.CommandTag,error){s.sql=append(s.sql,q);return pgconn.NewCommandTag("INSERT 0 1"),nil}

func TestIndependentExtR3PaidPreflightKeepsOrdinaryAudit(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);b:=trialTest(t)
 if b.add(trialEvent{Kind:"preflight"})!=nil {t.Fatal("phase")}
 t.Setenv(testKeyEnv,testKeyValue)
 g:=newProviderStub(t,`{"model":"gpt-6.2-sol","service_tier":"default",`+openAIReply(`{"action":"NO_TRADE","confidence":0.5}`,`{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
 c:=newProviderStub(t,`{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"action\":\"NO_TRADE\",\"confidence\":0.5}"}],"stop_reason":"end_turn","usage":{"service_tier":"standard","speed":"standard","input_tokens":100,"output_tokens":20}}`)
 ga,_:=newHTTPProviderForTestBase(g.srv.URL,"gpt",ProviderOpenAI,"gpt-6.2-sol",testKeyEnv)
 ca,_:=newHTTPProviderForTestBase(c.srv.URL,"claude",ProviderAnthropic,"claude-sonnet-5-5",testKeyEnv)
 h.rt.run.proposer,h.rt.run.checker=ga,ca
 spy:=&independentExtR3RecordingSpy{};h.rt.run.db,_=NewPGStore(spy,ExtVersion)
 if b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
 rep,err:=h.rt.Step(context.Background());if err!=nil {t.Fatal(err)}
 n:=0;for _,q:=range spy.sql {if strings.Contains(q,"INSERT INTO demo_ai_calls"){n++}}
 t.Logf("action=%s real-loopback-paid-calls=%d bookUsage=%d AI audit inserts=%d accountingCalls=%d",rep.Action,g.Calls+c.Calls,b.counts["usage"],n,h.rt.eng.Accounting().AICallsToday)
 if b.counts["usage"]!=2 {t.Fatal("fixture did not obtain two valid usages")}
 if n!=2 {t.Fatal("paid preflight bypassed the ordinary per-call model/context/usage recording path")}
}
