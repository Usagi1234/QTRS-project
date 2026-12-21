package mvp
import("context";"testing";"time";"github.com/jackc/pgx/v5")
func TestIndependentXAUR2PartialExitKeepsOwnManagement(t *testing.T){
 ctx,pool:=openDemoRepoDB(t)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
 db,e:=NewRollbackFixtureStore(tx,"independent-r2");if e!=nil{t.Fatal(e)}
 l,e:=NewLoopback(loopbackConfig(t),ScenarioNominal,ActionLong,loopbackAt);if e!=nil{t.Fatal(e)}
 if e=l.Prepare(ctx,true);e!=nil{t.Fatal(e)};if _,e=l.Runtime.Step(ctx);e!=nil{t.Fatal(e)}
 r:=l.Runtime;before:=r.eng.Exposure().FilledBaseQty
 if e=db.recordOrderEvent(ctx,"","unidentified-exit","EXIT_ACK_UNKNOWN","UNKNOWN",nil,nil,fixedNow);e!=nil{t.Fatal(e)}
 r.run.db=db;_ =r.Prepare(ctx,Prerequisites{},Health{DatabaseAvailable:true,AIAvailable:true})
 if !r.eng.verifiedRecoveryOwner(ctx){t.Fatal("setup does not independently verify own entry")}
 l.Venue.CloseBehaviour=[]SimBehaviour{{Outcome:SimPartialFill,FillFraction:.5},{Outcome:SimFillFull}}
 err:=r.eng.ExitPosition(ctx,"independent controlled close",noSleep)
 rec,re:=r.eng.Reconcile(ctx);if re!=nil{t.Fatal(re)}
 t.Logf("before=%v exit_error=%v remaining=%v verified=%v calls=%v",before,err,rec.Position.BaseQty,r.eng.verifiedRecoveryOwner(ctx),l.Venue.MutatingCalls())
 if rec.Position.BaseQty>0{t.Errorf("confirmed partial own exit must not make remaining own exposure unmanageable")}
 if rec.Position.BaseQty>0{
 in:=r.eng.PersistedIntent();stop,_:=protectionClientIDs(in);l.Venue.RemoveOrder(stop)
 rep,e:=r.Step(ctx);t.Logf("next_action=%s detail=%s error=%v",rep.Action,rep.Detail,e)
 if rep.Action=="HANDOVER"{t.Error("residual exact owned exposure loses stop repair after its confirmed partial close")}
 }
 })
}
func TestIndependentXAUR2DuplicateIntentDoesNotOverwriteTerms(t *testing.T){
 ctx,pool:=openDemoRepoDB(t)
 withDraftSchemaInRolledBackTx(ctx,t,pool,func(tx pgx.Tx){
 db,e:=NewRollbackFixtureStore(tx,"independent-duplicate");if e!=nil{t.Fatal(e)}
 at:=fixedNow;in:=Intent{IntentID:"same",SessionID:"s",ClientOrderID:"exact-own",Symbol:"XAUUSDT",Side:SideLong,BaseQty:.014,ReferencePx:3734.86,StopPrice:3697.51,TakeProfit:3790,CreatedUTC:at}
 if e=db.OpenSession(ctx,"s",at,"independent");e!=nil{t.Fatal(e)}
 if e=db.CommitIntent(ctx,in);e!=nil{t.Fatal(e)}
 if _,e=tx.Exec(ctx,"SAVEPOINT duplicate_probe");e!=nil{t.Fatal(e)}
 in.BaseQty=.028
 if e=db.CommitIntent(ctx,in);e==nil{t.Error("changed duplicate incorrectly accepted")}
 if _,e=tx.Exec(ctx,"ROLLBACK TO SAVEPOINT duplicate_probe");e!=nil{t.Fatal(e)}
 var q string;var n int
 if e=tx.QueryRow(ctx,"select base_quantity::text from demo_entry_intents where intent_id='same'").Scan(&q);e!=nil{t.Fatal(e)}
 if e=tx.QueryRow(ctx,"select count(*) from demo_position_episodes where intent_id='same'").Scan(&n);e!=nil{t.Fatal(e)}
 if trimNumeric(q)!="0.014"||n!=1{t.Fatalf("changed durable identity: quantity=%s episodes=%d",q,n)}
 state,e:=db.Recover(ctx);if e!=nil||!state.Episode.Active||state.Episode.Known||!state.Episode.FirstProvenFillUTC.IsZero(){t.Fatal(state.Episode,e)}
 _=context.Background();_=time.Second
 })
}

func TestIndependentXAUR2PartialExitWithoutQuarantine(t *testing.T){
 ctx:=context.Background();l,e:=NewLoopback(loopbackConfig(t),ScenarioNominal,ActionLong,loopbackAt);if e!=nil{t.Fatal(e)}
 if e=l.Prepare(ctx,true);e!=nil{t.Fatal(e)};if _,e=l.Runtime.Step(ctx);e!=nil{t.Fatal(e)}
 l.Venue.CloseBehaviour=[]SimBehaviour{{Outcome:SimPartialFill,FillFraction:.5},{Outcome:SimFillFull}}
 if e=l.Runtime.eng.ExitPosition(ctx,"independent control",noSleep);e!=nil{t.Fatal(e)}
 if x:=l.Runtime.eng.Exposure();x.FilledBaseQty!=0{t.Fatal(x)}
}
