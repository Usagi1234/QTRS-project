package mvp
import("context";"testing";"time";"net/http";"os";"path/filepath";"encoding/json";"qtrs/internal/demo";"github.com/jackc/pgx/v5";"strings";"github.com/jackc/pgx/v5/pgconn")

// A restore must use the recorded previous value, not treat every empty URL as a restore.
func TestIndependentExtR5NullCannotErasePinnedNonemptyEndpoint(t *testing.T){
 t.Setenv(extTokenEnv,extTokenValue); stub:=newDiscordStub(t,nil);reg,b:=extRegistrar(t,stub,ExtAuthBot)
 old:="https://old-owner.example/interactions";trial:="https://trial.example/interactions";stub.endpoint=old
 if _,err:=reg.SetInteractionsEndpoint(context.Background(),trial,true);err!=nil {t.Fatal(err)}
 resumed,err:=(&ExtTrial{book:resumeTrial(t,b)}).NewExtDiscordRegistrar("100","200",extTokenEnv,ExtAuthBot);if err!=nil {t.Fatal(err)}
 resumed.base=stub.srv.URL;end:=b.until;resumed.book.now=func()time.Time{return end.Add(time.Second)}
 before:=len(stub.methods);_,err=resumed.SetInteractionsEndpoint(context.Background(),"",true)
 t.Logf("pin=%q requested=null err=%v methods=%v actual=%q",old,err,stub.methods[before:],stub.endpoint)
 if err==nil || stub.endpoint!=trial {t.Error("null erased the trial endpoint during grace although the pinned previous value was nonempty")}
}

// Signed PINGs do not carry Owner scope. They must not spend the reserve promised to stop/close.
func TestIndependentExtR5StopReserveSurvivesNonOwnerPings(t *testing.T){
 h:=newDiscordHarness(t);b:=trialTest(t);if err:=b.advance("long");err!=nil {t.Fatal(err)};h.recv.ctl.trial=b
 w:=h.post(h.ownerBody("owner-start","start"),nil);if w.Code!=http.StatusOK || h.recv.ctl.Status(context.Background()).ControlState!=ControlStarted {t.Fatalf("start %d %s",w.Code,w.Body.String())}
 for i:=0;i<119;i++ {w=h.post(`{"type":1}`,nil);if w.Code!=http.StatusOK {t.Fatalf("ping %d refused early: %d",i,w.Code)}}
 before:=h.recv.Accepted;w=h.post(h.ownerBody("owner-stop","stop"),nil)
 t.Logf("discord=%d protocol=%d stop=%d body=%s accepted=%d->%d control=%s",b.counts["discord"],b.counts["protocol"],w.Code,w.Body.String(),before,h.recv.Accepted,h.recv.ctl.Status(context.Background()).ControlState)
 if h.recv.ctl.Status(context.Background()).ControlState!=ControlStopped {t.Error("Owner stop never reached controller after PINGs consumed the claimed control reserve")}
}

// Both usable provider passes are still refused when their actual accounting INSERT fails.
func TestIndependentExtR5AuditFailureCannotRecordProviderPass(t *testing.T){
 h:=newSynthHarness(t,ScenarioNominal,nil);b:=trialTest(t);if b.add(trialEvent{Kind:"preflight"})!=nil {t.Fatal("phase")}
 t.Setenv(testKeyEnv,testKeyValue)
 g:=newProviderStub(t,`{"model":"gpt-6.2-sol","service_tier":"default",`+openAIReply(`{"action":"NO_TRADE","confidence":0.5}`,`{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
 c:=newProviderStub(t,`{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"action\":\"NO_TRADE\",\"confidence\":0.5}"}],"stop_reason":"end_turn","usage":{"service_tier":"standard","speed":"standard","input_tokens":100,"output_tokens":20}}`)
 ga,_:=newHTTPProviderForTestBase(g.srv.URL,"gpt",ProviderOpenAI,"gpt-6.2-sol",testKeyEnv);ca,_:=newHTTPProviderForTestBase(c.srv.URL,"claude",ProviderAnthropic,"claude-sonnet-5-5",testKeyEnv)
 h.rt.run.proposer,h.rt.run.checker=ga,ca;h.rt.run.db,_=NewPGStore(&extR5AuditFailSpy{},ExtVersion)
 if b.bind(h.svc.Process)!=nil {t.Fatal("bind")};rep,err:=h.rt.Step(context.Background());if err!=nil {t.Fatal(err)}
 t.Logf("detail=%s calls=%d passes=%d/%d usage=%d auditFailed=%v",rep.Detail,g.Calls+c.Calls,b.counts["pass-gpt"],b.counts["pass-claude"],b.counts["usage"],h.rt.run.auditFailed)
 if g.Calls+c.Calls!=1 || !h.rt.run.auditFailed {t.Fatal("fault was not exercised")}
 if b.counts["pass-gpt"]!=0 || b.counts["pass-claude"]!=0 || b.advance("ai")==nil {t.Error("unrecorded calls admitted AI")}
}

type extR5AuditFailSpy struct{independentExtR3RecordingSpy}
func(s *extR5AuditFailSpy)Exec(ctx context.Context,q string,a ...any)(pgconn.CommandTag,error){
 if strings.Contains(q,"INSERT INTO demo_ai_calls"){return pgconn.CommandTag{},ErrRecorderUnavailable};return s.independentExtR3RecordingSpy.Exec(ctx,q,a...)
}

// Exercise the changed startup settlement in the actual shared assembly,
// with only the settlement's final audit INSERT failing. Always rollback.
type extR5SettlementAuditFail struct{PGConn;failures int}
func(s *extR5SettlementAuditFail)Exec(ctx context.Context,q string,a ...any)(pgconn.CommandTag,error){
 if strings.Contains(q,"INSERT INTO demo_audit_events") && len(a)>2 && a[2]=="EXT_ENTRY_SETTLED_ABSENT" {s.failures++;return pgconn.CommandTag{},ErrRecorderUnavailable};return s.PGConn.Exec(ctx,q,a...)
}
func TestIndependentExtR5SQLSettlementAuditFailureBlocksStartup(t *testing.T){
 ctx,pool:=openDemoRepoDB(t);baseline:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  store,_:=NewPGStore(tx,ExtVersion);id:="review-r5-settlement-audit";at:=loopbackAt.Add(-time.Minute)
  in:=Intent{SessionID:id,IntentID:id+"-intent",ClientOrderID:id+"-client",Symbol:"BTCUSDT",Side:SideLong,BaseQty:.001,ReferencePx:60000,StopPrice:59700,TakeProfit:60450,CreatedUTC:at}
  if err:=store.OpenSession(ctx,id,at,ExtVersion);err!=nil {t.Fatal(err)};if err:=store.CommitIntent(ctx,in);err!=nil {t.Fatal(err)}
  wrapped:=&extR5SettlementAuditFail{PGConn:tx};runtimeStore,_:=NewPGStore(wrapped,ExtVersion)
  h:=newExtR4Harness(t,ActionLong,nil);h.rt.run.db=runtimeStore;h.rt.eng.recorder=runtimeStore;b:=trialTest(t);if b.advance("long")!=nil || b.bind(h.svc.Process)!=nil {t.Fatal("bind")}
  res,err:=(&ExtTrial{book:b}).StartStage(ctx,h.svc.Process);st:=h.status();trail,qerr:=store.EntryTrail(ctx,in.ClientOrderID);if qerr!=nil {t.Fatal(qerr)}
  t.Logf("actual settlement audit failures=%d start accepted=%v err=%v db=%v slot=%s incomplete=%v unresolved=%v",wrapped.failures,res.Accepted,err,st.DatabaseAvailable,st.SlotState,st.AuditIncomplete,trail.Unresolved)
  if wrapped.failures!=1 {t.Fatal("settlement-audit failure was not exercised")}
  if res.Accepted || st.DatabaseAvailable {t.Error("actual failed startup settlement audit was overwritten by healthy startup state and /start accepted")}
 });if after:=r2VerifyBaseline(t,ctx,pool);after!=baseline {t.Fatal("baseline changed")};t.Log("after rollback baseline="+baseline)
}

// The book's persisted pre-wire history is read from disk across handles.
// Attempted and unreadable histories cannot manufacture a zero-wire proof.
func TestIndependentExtR5SQLNoSendEvidenceTracksHistory(t *testing.T){
 ctx,pool:=openDemoRepoDB(t);baseline:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  store,_:=NewPGStore(tx,ExtVersion);id:="review-r5-wire-proof";at:=loopbackAt.Add(-time.Minute)
  in:=Intent{SessionID:id,IntentID:id+"-intent",ClientOrderID:id+"-client",Symbol:"BTCUSDT",Side:SideLong,BaseQty:.001,ReferencePx:60000,StopPrice:59700,TakeProfit:60450,CreatedUTC:at}
  if err:=store.OpenSession(ctx,id,at,ExtVersion);err!=nil {t.Fatal(err)};if err:=store.CommitIntent(ctx,in);err!=nil {t.Fatal(err)}
  b:=trialTest(t);other:=resumeTrial(t,b);if b.advance("long")!=nil {t.Fatal("advance")}
  if err:=b.place(demo.OrderRequest{ClientOrderID:in.ClientOrderID,Type:"MARKET",Side:"BUY",Quantity:"0.001"});err!=nil {t.Fatal(err)}
  attempts:=other.wireAttemptsFor(in.ClientOrderID);ev:=AbsentEntryEvidence{IntentID:in.IntentID,ClientOrderID:in.ClientOrderID,WireAttempts:attempts,BookProvenNoSend:attempts==0,Source:"independent-second-handle",AtUTC:at}
  if err:=store.SettleAbsentEntry(ctx,ev);err==nil {t.Error("a reserved UNKNOWN wire attempt was settled absent")};trail,_:=store.EntryTrail(ctx,in.ClientOrderID)
  t.Logf("attempts from other handle=%d intent still unresolved=%v",attempts,trail.Unresolved)
  if attempts!=1 || !trail.Unresolved {t.Error("pre-wire UNKNOWN history was lost")}
 });if after:=r2VerifyBaseline(t,ctx,pool);after!=baseline {t.Fatal("baseline changed")};t.Log("after rollback baseline="+baseline)
}

// An ordinary concurrent writer creates its numbered slot before writing it.
// A final family reservation must re-check its deadline AFTER catching up.
func TestIndependentExtR5SQLReservationRechecksDeadlineAfterBookSync(t *testing.T){
 ctx,pool:=openDemoRepoDB(t);baseline:=r2VerifyBaseline(t,ctx,pool)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
  end:=time.Now().Add(-trialCloseOutGrace+80*time.Millisecond)
  b,err:=openTrial(filepath.Join(t.TempDir(),"book"),strings.Repeat("c",64),true,end);if err!=nil {t.Fatal(err)}
  rec:=trialRecord{b.id,b.previous,b.seq,trialEvent{Kind:"demo",Number:1}};raw,_:=json.Marshal(rec);path:=b.next()
  f,err:=os.OpenFile(path,os.O_WRONLY|os.O_CREATE|os.O_EXCL,0600);if err!=nil {t.Fatal(err)}
  ready:=make(chan struct{});var first bool
  b.now=func()time.Time{if !first {first=true;close(ready)};return time.Now()}
  done:=make(chan error,1)
  go func(){<-ready;time.Sleep(120*time.Millisecond);_,e:=f.Write(raw);if e==nil {e=f.Sync()};ce:=f.Close();if e==nil {e=ce};done<-e}()
  store,_:=NewPGStore(&trialSQL{Conn:tx.Conn(),book:b},ExtVersion)
  err=store.RecordAudit(ctx,AuditRecord{Kind:"REVIEW_AFTER_ENDED",Detail:"rollback-only",AtUTC:time.Now()})
  if e:=<-done;e!=nil {t.Fatal(e)}
  var n int;if e:=tx.QueryRow(ctx,"SELECT count(*) FROM demo_audit_events WHERE kind='REVIEW_AFTER_ENDED'").Scan(&n);e!=nil {t.Fatal(e)}
  t.Logf("audit err=%v end passed=%v rows actually written=%d sql=%d write=%d audit=%d",err,time.Now().After(end.Add(trialCloseOutGrace)),n,b.counts["sql"],b.counts["write"],b.counts["audit"])
  // The first SQL reservation itself was appended after the final deadline,
  // even if the next family reservation prevented the eventual INSERT.
  if b.counts["sql"]!=0 || n!=0 {t.Error("new SQL reservation occurred after grace while catching up an ordinary concurrent book writer")}
 });if after:=r2VerifyBaseline(t,ctx,pool);after!=baseline {t.Fatal("baseline changed")};t.Log("after rollback baseline="+baseline)
}

type extR5RoundTrip func(*http.Request)(*http.Response,error)
func(f extR5RoundTrip)RoundTrip(r *http.Request)(*http.Response,error){return f(r)}

// An ordinary sibling writer may leave its numbered slot incomplete briefly.
// The read is inside authority; the later PATCH must pass its OWN final gate.
func TestIndependentExtR5RestoreWireRechecksDeadlineAfterBookSync(t *testing.T){
 t.Setenv(extTokenEnv,extTokenValue);stub:=newDiscordStub(t,nil);reg,b:=extRegistrar(t,stub,ExtAuthBot)
 old:="https://old-owner.example/interactions";trial:="https://trial.example/interactions";stub.endpoint=old
 if _,err:=reg.SetInteractionsEndpoint(context.Background(),trial,true);err!=nil {t.Fatal(err)}
 start:=time.Now();end:=b.until;b.now=func()time.Time{return end.Add(trialCloseOutGrace-80*time.Millisecond).Add(time.Since(start))}
 orig:=reg.hc.Transport;if orig==nil {orig=http.DefaultTransport};done:=make(chan error,1);injected:=false
 reg.hc.Transport=extR5RoundTrip(func(req *http.Request)(*http.Response,error){
  resp,err:=orig.RoundTrip(req)
  if err==nil && req.Method==http.MethodGet && !injected {
   injected=true;b.mu.Lock();rec:=trialRecord{b.id,b.previous,b.seq,trialEvent{Kind:"demo",Number:1}};raw,_:=json.Marshal(rec);path:=b.next();b.mu.Unlock()
   f,e:=os.OpenFile(path,os.O_WRONLY|os.O_CREATE|os.O_EXCL,0600);if e!=nil {done<-e;return resp,err}
   go func(){time.Sleep(120*time.Millisecond);_,e:=f.Write(raw);if e==nil {e=f.Sync()};ce:=f.Close();if e==nil {e=ce};done<-e}()
  };return resp,err
 })
 before:=len(stub.methods);_,err:=reg.SetInteractionsEndpoint(context.Background(),old,true)
 if e:=<-done;e!=nil {t.Fatal(e)}
 t.Logf("restore err=%v past grace=%v methods=%v endpoint=%q discord=%d",err,b.now().After(end.Add(trialCloseOutGrace)),stub.methods[before:],stub.endpoint,b.counts["discord"])
 if stub.endpoint!=trial {t.Error("actual restoration PATCH went out after its final deadline while reservation caught up a concurrent writer")}
}
