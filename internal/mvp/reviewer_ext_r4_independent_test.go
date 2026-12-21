package mvp

import (
 "context"
 "net/http"
 "strings"
 "testing"
 "time"
 "qtrs/internal/demo"
 "github.com/jackc/pgx/v5"
)

// Advance only AFTER the real final family read completed and BEFORE the
// cancellation's own reservation. The read is legitimately in flight across
// the deadline. The cancel has not yet passed its final admission check.
type extR4DeadlineReader struct { DemoReader; cross func() }
func (r extR4DeadlineReader) OpenAlgoOrders(ctx context.Context,s string)([]demo.OpenOrder,error) {
 orders,err:=r.DemoReader.OpenAlgoOrders(ctx,s)
 if err==nil {r.cross()};return orders,err
}
func TestIndependentExtR4CancelRechecksDeadlineAfterRead(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);b:=trialTest(t)
 if b.advance("long")!=nil || b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
 h.command("/start");h.stepUntil(3,"protected",filledAndProtected)
 ids:=h.svc.Venue.OpenConditional();if len(ids)==0 {t.Fatal("no protection")}
 v:=h.svc.Process.venue;end:=b.until;at:=end.Add(trialCloseOutGrace-time.Millisecond)
 b.now=func()time.Time{return at}
 v.reader=extR4DeadlineReader{DemoReader:v.reader,cross:func(){at=end.Add(trialCloseOutGrace+time.Millisecond)}}
 before:=len(h.svc.Venue.Mutations());wire:=b.counts["wire"]
 err:=v.CancelOrder(context.Background(),ids[0])
 t.Logf("err=%v wire %d->%d calls=%v remaining protection=%v",err,wire,b.counts["wire"],h.svc.Venue.Mutations()[before:],h.svc.Venue.OpenConditional())
 if len(h.svc.Venue.Mutations())!=before || b.counts["wire"]!=wire {t.Fatal("new cancellation reservation and real wire send occurred after the final deadline")}
}

// The documented operator order must be navigable after either a naturally
// triggered stop or a deterministic SHORT close. A flat stage is normal.
func TestIndependentExtR4FlatShortCanReachRequiredNextStage(t *testing.T) {
 b:=trialTest(t)
 long:=newExtR4Harness(t,ActionLong,nil);extR4Lifecycle(t,long,&ExtTrial{book:b},"long","BUY")
 short:=newExtR4Harness(t,ActionShort,long);extR4Lifecycle(t,short,&ExtTrial{book:b},"short","SELL")
 err:=b.advance("recovery")
 t.Logf("flat SHORT phase=%s active=%v advance recovery=%v",b.phase,b.active,err)
 if err!=nil {t.Fatal("completed flat SHORT cannot reach recovery/preflight in the forward-only operator plan")}
}

// The promised package-wide protocol-body allowance must survive restart.
// No real Discord or credential is involved: use independently signed local
// harness traffic, with an invalid signature, exactly as the adopted test.
func TestIndependentExtR4RefusalAllowanceSurvivesRestart(t *testing.T) {
 b:=trialTest(t);total:=0
 for generation:=0;generation<2;generation++ {
  h:=newDiscordHarness(t);h.recv.ctl.trial=resumeTrial(t,b)
  for i:=0;i<extProtocolAllowance;i++ {
   w:=h.post(`{"type":1}`,func(r *http.Request){r.Header.Set("X-Signature-Ed25519",strings.Repeat("00",64))})
   if w.Body.Len()>0 {total++}
  }
 }
 t.Logf("body replies across two process-equivalent receivers=%d promised package bound=%d book=%v",total,extProtocolAllowance,b.counts)
 if total>extProtocolAllowance {t.Fatal("protocol allowance resets with the receiver and is not a persistent package ceiling")}
}

func TestIndependentExtR4RestoreNonemptyPreviousEndpointInGrace(t *testing.T) {
 t.Setenv(extTokenEnv,extTokenValue);stub:=newDiscordStub(t,nil);reg,b:=extRegistrar(t,stub,ExtAuthBot)
 old:="https://old-owner.example/interactions";stub.endpoint=old
 prev,err:=reg.SetInteractionsEndpoint(context.Background(),"https://new-trial.example/interactions",true)
 if err!=nil || prev!=old {t.Fatal("initial setup",prev,err)}
 // The existing stub records the PATCH but does not update its GET state.
 // Reflect the acknowledged setup before probing the later restore.
 stub.endpoint="https://new-trial.example/interactions"
 end:=b.until;b.now=func()time.Time{return end.Add(time.Second)}
 before:=len(stub.methods);_,err=reg.SetInteractionsEndpoint(context.Background(),prev,true)
 t.Logf("restore err=%v methods added=%v endpoint=%s",err,stub.methods[before:],stub.endpoint)
 if err!=nil || stub.endpoint!=old {t.Fatal("legitimate nonempty previous endpoint cannot be restored within the declared grace")}
}

func TestIndependentExtR4InvalidPreflightCannotAdvance(t *testing.T) {
 h:=newSynthHarness(t,ScenarioNominal,nil);b:=trialTest(t)
 if b.add(trialEvent{Kind:"preflight"})!=nil {t.Fatal("phase")}
 t.Setenv(testKeyEnv,testKeyValue)
 g:=newProviderStub(t,`{"model":"gpt-6.2-sol","service_tier":"default",`+openAIReply(`{"action":"NO_TRADE","confidence":2}`,`{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
 c:=newProviderStub(t,`{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"action\":\"NO_TRADE\",\"confidence\":2}"}],"stop_reason":"end_turn","usage":{"service_tier":"standard","speed":"standard","input_tokens":100,"output_tokens":20}}`)
 ga,_:=newHTTPProviderForTestBase(g.srv.URL,"gpt",ProviderOpenAI,"gpt-6.2-sol",testKeyEnv)
 ca,_:=newHTTPProviderForTestBase(c.srv.URL,"claude",ProviderAnthropic,"claude-sonnet-5-5",testKeyEnv)
 h.rt.run.proposer,h.rt.run.checker=ga,ca
 h.rt.run.db,_=NewPGStore(&independentExtR3RecordingSpy{},ExtVersion)
 if b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
 rep,err:=h.rt.Step(context.Background());if err!=nil {t.Fatal(err)}
 err=b.advance("ai")
 t.Logf("preflight=%s calls=%d usage=%d advance=%v phase=%s",rep.Detail,g.Calls+c.Calls,b.counts["usage"],err,b.phase)
 if !strings.Contains(rep.Detail,"unavailable") {t.Fatal("fixture was not rejected")}
 if err==nil {t.Fatal("two rejected preflight decisions still satisfy the persistent AI admission prerequisite")}
}

func TestIndependentExtR4SQLDeadlineRealAudit(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t);before:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  b:=trialTest(t);end:=b.until;at:=end.Add(time.Second);b.now=func()time.Time{return at}
  store,err:=NewPGStore(&trialSQL{Conn:tx.Conn(),book:b},ExtVersion);if err!=nil {t.Fatal(err)}
  if err=store.RecordAudit(ctx,AuditRecord{Kind:"REVIEW_GRACE",Detail:"rollback-only",AtUTC:at});err!=nil {t.Fatal("real close-out audit unavailable during grace",err)}
  at=end.Add(trialCloseOutGrace);sql,write:=b.counts["sql"],b.counts["write"]
  if err=store.RecordAudit(ctx,AuditRecord{Kind:"REVIEW_ENDED",AtUTC:at});err==nil {t.Fatal("audit admitted at ended deadline")}
  if b.counts["sql"]!=sql || b.counts["write"]!=write {t.Fatal("ended audit consumed capacity")}
  var n int;if err=tx.QueryRow(ctx,"SELECT count(*) FROM demo_audit_events WHERE kind='REVIEW_GRACE'").Scan(&n);err!=nil || n!=1 {t.Fatal("real audit not stored in rollback transaction",n,err)}
 })
 if after:=r2VerifyBaseline(t,ctx,pool);after!=before {t.Fatal("baseline changed")}
 t.Log("guarded rollback real audit works within grace and refuses exactly at grace end; baseline="+before)
}

// Material caller sequence: N2c deliberately leaves this ordinary intent
// unresolved, then the runbook proceeds to S3. Populate the EXACT row shape
// inside an always-rollback transaction, and restore it through the healthy
// shared composition. This checks the restored unresolved-slot prerequisite
// itself, not a positive durable-entry claim from a rollback fixture.
func TestIndependentExtR4SQLN2cThenS3HasSettlementPath(t *testing.T) {
 ctx,pool:=openDemoRepoDB(t);before:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  store,err:=NewPGStore(tx,ExtVersion);if err!=nil {t.Fatal(err)}
  id:="EXT-N2-N2c-aaaaaaaaaaaaaaaa";at:=loopbackAt.Add(-time.Minute)
  if err=store.OpenSession(ctx,id,at,ExtVersion);err!=nil {t.Fatal(err)}
  in:=Intent{SessionID:id,IntentID:id+"-intent",ClientOrderID:id+"-client",Symbol:"BTCUSDT",Side:SideLong,BaseQty:.001,ReferencePx:60000,StopPrice:59700,TakeProfit:60450,DecisionNote:"EXT-001 NO WIRE",CreatedUTC:at}
  if err=store.CommitIntent(ctx,in);err!=nil {t.Fatal(err)}
  state,err:=store.Recover(ctx);if err!=nil || !extUnresolved(state,in.IntentID){t.Fatal("bad N2c fixture",err)}
  h:=newExtR4Harness(t,ActionLong,nil);h.rt.run.db=store
  b:=trialTest(t);if b.advance("long")!=nil || b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
  trial:=&ExtTrial{book:b};res,err:=trial.StartStage(ctx,h.svc.Process)
  _,lookupErr:=h.rt.eng.ResolveUnknownEntry(ctx,in.ClientOrderID)
  state,readErr:=store.Recover(ctx);if readErr!=nil {t.Fatal(readErr)}
  exp:=h.rt.eng.Exposure();t.Logf("start accepted=%v err=%v state=%s client=%s lookup=%v SQL still unresolved=%v wire=%v",res.Accepted,err,exp.State,exp.ClientID,lookupErr,extUnresolved(state,in.IntentID),h.svc.Venue.Mutations())
  if exp.State==SlotAmbiguous && exp.ClientID==in.ClientOrderID && extUnresolved(state,in.IntentID) {t.Error("S2 N2c residue restores the same unresolved slot; ordinary complete absence does not settle it, and the runbook has no settlement before S3")}
 })
 if after:=r2VerifyBaseline(t,ctx,pool);after!=before {t.Fatal("baseline changed")}
 t.Log("after rollback baseline="+before)
}
