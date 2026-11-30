# QTRS — Quantitative Trading Research System

> Roadmap สำหรับ Solo Developer | Research-first | เงินจริง 0 บาท

## Development checklist

| Milestone | Phase | Status |
|---|---|---|
| M1 | 0–2 | Phase 0 complete; Phase 1 not started |
| M2 | 3 | Not started |
| M3 | 4–5 | Not started |
| M4 | 6 | Not started |
| M5 | 7–8 | Not started |

## 1. ขอบเขตและเป้าหมาย

- ตลาด: Binance Spot, BTCUSDT เป็นตลาดวิจัยเริ่มต้น (ไม่ใช่การยืนยันสิทธิ์ซื้อขายในไทย)
- Timeframe: 15m สำหรับสัญญาณ, 1h สำหรับบริบท; คาดการณ์ล่วงหน้า 60 นาที
- Virtual capital: 1,000 THB เทียบเป็น USDT ด้วยอัตราแลกเปลี่ยน ณ วันเริ่มจำลองที่บันทึกไว้; รายงานผลเป็น USDT และ THB ตามสมมติฐาน FX ที่ระบุ
- Go + PostgreSQL เป็นระบบหลัก, Python สำหรับ ML, Next.js สำหรับ dashboard ภายหลัง
- เป้าหมายวิจัย: ทดสอบว่ากลุ่มสัญญาณที่เลือกมีความแม่น 80–90% ได้หรือไม่ ไม่ใช่ข้อรับประกันหรือเหตุให้ปรับโมเดลจนตัวเลขสวย
- ไม่มี trading API key, leverage, short, การฝากหรือถอนเงินจริงในขอบเขตนี้

## 2. Architecture

```mermaid
flowchart TD
  A[Public REST / historical files / WebSocket] --> B[Go Collector]
  B --> C[(PostgreSQL)]
  C --> D[Feature Engine]
  D --> E[Python Training and Inference]
  E --> F[Prediction Registry]
  F --> G[Signal and Risk Engine]
  G --> H[Backtest / Paper Broker]
  F --> I[Outcome Evaluator]
  H --> C
  I --> C
  C --> J[Reports / Dashboard]
  G --> K[Notification Outbox]
  J --> K
  K --> L[Discord Webhook]
```

เริ่มด้วย modular monolith และ Python CLI สำหรับการวิจัย ไม่จำเป็นต้องมี microservices, Redis หรือ Kubernetes; เพิ่ม inference HTTP service เมื่อใช้งาน live research จริง

```text
qtrs/
  cmd/qtrs/                 # CLI, worker
  internal/
    config/
    market/                 # REST, WS, import
    storage/
    features/
    prediction/
    strategy/
    backtest/
    paper/
    evaluation/
    notification/
    scheduler/
  research/                 # Python train/evaluate, notebooks
  migrations/
  configs/
  tests/fixtures/
  artifacts/                # model and experiment metadata
  web/                      # optional dashboard
  docs/
  compose.yaml
  .env.example
  .gitignore
```

## 3. Phase 0 — Initialize project (1–2 วันโดยประมาณ)

- [x] สร้าง Git repository, Go module, Python virtual environment, PostgreSQL ด้วย Docker Compose
- [x] ตั้ง config, logging, migrations, CI (`go test ./...`, Python tests)
- [x] แยก dev/test DB; ใช้ UTC ภายในระบบและ Asia/Bangkok สำหรับรายงาน
- [x] ตั้ง `LIVE_TRADING_ENABLED=false` และไม่มี execution adapter จริง
- [x] ระบุ experiment protocol และ version config ก่อนดูผล

**Exit gate:** เปิด DB และ worker ได้, migrations ทำซ้ำได้, test ผ่าน, ไม่มี secret ใน Git — **passed (2026-11-30)**

## 4. Phase 1 — Market Data (3–7 วัน)

- [ ] ดาวน์โหลด BTCUSDT Spot klines 15m และ 1h ย้อนหลัง 3–5 ปีจาก https://data.binance.vision/
- [ ] ตรวจ checksum เมื่อมี, บันทึก source และช่วงเวลา; normalize timestamp (ไฟล์ Spot ตั้งแต่ 2025 ใช้ microseconds ตามเอกสาร)
- [ ] REST endpoint สำหรับ backfill: `GET https://data-api.binance.vision/api/v3/klines?symbol=BTCUSDT&interval=15m&limit=1000`
- [ ] paginate ด้วย startTime; deduplicate และตรวจ gap, OHLC invariant, volume >= 0
- [ ] เชื่อม `wss://data-stream.binance.vision/ws/btcusdt@kline_15m` และ stream 1h; รับเฉพาะแท่งปิด (`k.x=true`) เข้า prediction pipeline
- [ ] reconnect/backoff, REST gap-fill, ping/pong ตาม protocol; ตรวจ rate limits และห้ามใช้ข้อมูลแท่งที่ยังไม่ปิด

**Exit gate:** import ซ้ำไม่เกิด duplicate, ไม่มี gap ที่ไม่ได้อธิบาย, replay fixture ให้ผลตรงกัน, restart แล้วเติมข้อมูลที่ขาดได้

## 5. Phase 2 — Features & Labels (3–5 วัน)

- [ ] สร้าง returns, log returns, EMA 20/50/200, RSI14, ATR14, MACD, volume z-score, rolling volatility
- [ ] ใช้เฉพาะข้อมูล ณ เวลาปิดแท่ง t; join 1h เฉพาะแท่งที่ปิดแล้ว ณ t; warm-up ให้ครบ
- [ ] label หลัก: `y=1` เมื่อ close(t+4 bars) > close(t), มิฉะนั้น 0; กำหนดกรณีราคาเท่ากันไว้ชัดเจน
- [ ] label แยกสำหรับ economic signal: ผลตอบแทนจากราคาเข้าแท่งถัดไปถึง horizon หลังต้นทุน > 0; ห้ามสับสนกับ label ทิศทาง
- [ ] บันทึก feature_version, label_version, as_of, target_at; ไม่ให้ future data เข้า feature
- [ ] ตรวจผล indicators ด้วย fixtures และ independent reference เช่น pandas

**Exit gate:** feature reproducible; ไม่มี NaN หลัง warm-up; การแก้ราคาอนาคตไม่เปลี่ยน features ในอดีต

## 6. Phase 3 — Backtest Engine (5–10 วัน)

- [ ] สร้าง event loop ตามลำดับเวลา: candle close → signal → order → next available fill → portfolio update
- [ ] ใช้ Spot long/flat เท่านั้น, เงินจำลอง, position ไม่เกิน cash, fee และ slippage configurable
- [ ] ทดสอบ baseline: Buy & Hold, always-up classifier, EMA crossover และ RSI rules
- [ ] คำนวณ minimum notional, quantity step, rounding ตาม exchange metadata; ใช้ decimal หรือ fixed-point กับเงิน
- [ ] หาก TP และ SL ถูกแตะในแท่งเดียวกัน ให้ใช้กรณีเสียเปรียบหรือข้อมูลละเอียดกว่า; ห้ามเลือกผลที่ดีที่สุดย้อนหลัง
- [ ] mark-to-market equity, fee ledger, realized/unrealized PnL, turnover, max drawdown, exposure
- [ ] stress test ต้นทุน 1x/2x และ delay; บันทึก config/data hash/git commit/run ID

**Exit gate:** cash/position ledger reconcile, fixture ที่รู้ผลล่วงหน้าผ่าน, ไม่มี fill ที่ราคา close ของแท่งสัญญาณโดยไม่จำลอง latency

## 7. Phase 4 — Prediction Models (5–10 วัน)

- [ ] เริ่ม Logistic Regression, ต่อด้วย XGBoost; ไม่ต้องเริ่ม deep learning
- [ ] แบ่งตามเวลา เช่น train 60%, validation 20%, final test 20%; ห้าม random shuffle
- [ ] purge ตัวอย่างที่ label horizon ทับเขตแบ่งชุด (อย่างน้อย 4 แท่ง 15m สำหรับ label 1h) และใช้ walk-forward; พิจารณา embargo ตาม dependency
- [ ] fit preprocessing เฉพาะ train; tune hyperparameters ใน validation เท่านั้น
- [ ] calibrate probability ด้วย sigmoid/isotonic บนข้อมูล calibration ที่แยกตามเวลา ไม่ใช้ final test
- [ ] กำหนด threshold 0.80/0.90 บน validation, lock threshold ก่อน final test
- [ ] เก็บ model artifact, feature order, training period, library versions และ metrics; fail closed หาก feature ไม่ตรง schema

**Exit gate:** inference deterministic, model version traceable, มี baseline และผล out-of-sample; หากไม่เหนือ baseline ให้ปรับ hypothesis โดยไม่แตะ final test ซ้ำ

## 8. Phase 5 — Statistical & Economic Validation (5–10 วัน)

### Metrics

| Metric | นิยาม / เป้าหมายทดลอง |
|---|---|
| Direction accuracy | จำนวนทำนายทิศทางถูก / จำนวนที่ประเมิน |
| Selected precision | จำนวนสัญญาณที่เลือกแล้วถูก / จำนวนสัญญาณที่เลือก |
| Coverage | สัญญาณที่เลือก / โอกาสทำนายทั้งหมด |
| Calibration | reliability plot, Brier score, log loss; เทียบ baseline |
| Win rate | จำนวน trade ที่มีกำไรสุทธิ / trade ที่ปิด |
| Net return | ผลตอบแทนหลังค่าธรรมเนียมและ slippage |
| Profit factor | gross net winning PnL / absolute gross net losing PnL |
| Max drawdown | การลดลงสูงสุดจาก equity peak |

- [ ] รายงาน confidence buckets พร้อมจำนวนตัวอย่างและ observed accuracy
- [ ] เป้าหมาย 80–90% ใช้เฉพาะ selected signals; เริ่มประเมินเมื่อมีอย่างน้อย 200 สัญญาณที่ settle แล้ว (ไม่ใช่หลักฐานเพียงพอโดยตัวมันเอง)
- [ ] ใช้ block bootstrap หรือวิธีคำนึงถึง autocorrelation เพราะ horizon ทับกัน; รายงาน 95% CI และ non-overlapping sensitivity
- [ ] ถ้าจะกล่าวว่า accuracy อย่างน้อย 80% ให้ lower confidence bound สนับสนุน 80%; หากไม่ถึงให้รายงานว่าไม่ผ่าน/หลักฐานไม่พอ
- [ ] ตรวจผลแยก bull/bear/sideways, coverage, trading frequency, fee stress, เปรียบเทียบ Buy & Hold ในช่วงเดียวกัน
- [ ] เป้าหมายเบื้องต้น: net return > 0, PF > 1.5, MDD <= 15%, ผลไม่พึ่งช่วงตลาดเดียว; ไม่ถือเป็นมาตรฐานรับประกันกำไร
- [ ] ควบคุม multiple testing; final holdout ใช้ตัดสินหนึ่งครั้ง หากนำไป tune ต้องสร้าง holdout ใหม่ในอนาคต

**Exit gate:** มีรายงานพร้อม evidence; ถ้าไม่ผ่านให้หยุดที่ research ไม่ลดเกณฑ์เพื่อบังคับเปิดเงินจริง

## 9. Phase 6 — Live Research & Discord (3–5 วัน)

- [ ] ทุกแท่ง 15m ปิด: ตรวจ data freshness → compute → predict → persist; idempotency key = symbol + timeframe + candle close + model version
- [ ] ทุก 1h: market regime summary และสรุป metrics; settle prediction แต่ละรายการทันทีเมื่อแท่งเป้าหมายปิด (ไม่ต้องรอรายงานรายชั่วโมง)
- [ ] Signal alert เฉพาะ threshold และ economic filter ที่กำหนด; ไม่ส่ง BUY หาก model ยังไม่ validated ให้ใช้ `RESEARCH SIGNAL`
- [ ] ทุกวัน 00:05 Asia/Bangkok: สรุปวันก่อนหน้า, accuracy, coverage, costs, unresolved predictions
- [ ] Outbox + retry + dead letter; no duplicate logical events; Discord อาจส่งซ้ำได้หาก request timeout หลังรับข้อความ
- [ ] เมื่อข้อมูลขาด, model error หรือ stale ให้แจ้ง system log และงด signal

อ่านคู่มือ `DISCORD_WEBHOOK_SETUP.md` แยกต่างหาก

**Exit gate:** end-to-end replay และ mock webhook ผ่าน, prediction ถูก settle เพียงครั้งเดียว, alert ไม่ทำให้ pipeline หยุด

## 10. Phase 7 — Paper Trading (อย่างน้อย 90 วันตามปฏิทิน)

- [ ] Virtual wallet 1,000 THB equivalent; long-only; ไม่มีเงินจริง
- [ ] ค่าเริ่มต้น: 1 position, risk <= 1% equity ต่อ trade (planned risk ไม่ใช่การรับประกัน), no leverage
- [ ] position size = min(cash available after costs, risk budget / stop distance fraction); ถ้าต่ำกว่า minimum order ให้ skip; stop fill อาจแย่กว่าราคาเป้าหมาย
- [ ] จำลอง bid/ask หรือ slippage, latency, partial fills ถ้าข้อมูลรองรับ; ห้ามใช้ผล backtest fill เป็นเงินจริง
- [ ] บันทึกทุก signal รวม rejected/skipped พร้อมเหตุผล
- [ ] Freeze strategy/model ในแต่ละรอบประเมิน; หากเปลี่ยน version ให้รายงานแยก ไม่รวมเพื่อทำตัวเลขสวย
- [ ] ตรวจ drift และ data freshness, daily loss limit (เสนอ 3% equity), pause เมื่อ MDD ถึง 15% หรือ data integrity fail
- [ ] ทดสอบกับข้อมูลตลาดที่จะเทรดจริงในอนาคต เช่น Binance TH ถ้าจะใช้ตลาดนั้น; fees, FX, pairs, order filters อาจต่างกัน

**Exit gate:** ผ่าน 90 วันและมี sample เพียงพอ, ผลหลังต้นทุนและ confidence interval สนับสนุน hypothesis, ผ่าน stress test และไม่มี unresolved critical errors; ไม่ผ่านให้ขยายการทดสอบหรือหยุด

## 11. Phase 8 — Dashboard & Final Review (3–5 วัน)

- [ ] หน้า overview: equity, drawdown, fees, open positions
- [ ] หน้า predictions: model confidence, actual outcome, calibration, coverage
- [ ] หน้า experiments: compare models/runs/benchmarks, export CSV
- [ ] หน้า operational health: freshness, gaps, queue, worker heartbeat
- [ ] README สำหรับ reproduce, runbook สำหรับ restart, backup/restore, model rollback
- [ ] สรุปผล GO / NO-GO และข้อจำกัด; จบ scope research โดยไม่ส่งเงินจริง

## 12. Phase 9 — Optional Live Bot (โครงการถัดไปเท่านั้น)

หลังผ่าน gate และตัดสินใจใหม่: ตรวจสิทธิ์ใช้ exchange ในไทยและเงื่อนไขบัญชี, execution adapter, testnet (ถ้ารองรับ), API key จำกัดสิทธิ์และ IP, ปิด withdrawal, reconcile orders, kill switch และ manual approval. ผล research ไม่รับประกัน live return. ไม่เปิดเงินจริงโดยอัตโนมัติ

## 13. Database design (logical schema)

| Table | Fields / key |
|---|---|
| candles | exchange, symbol, timeframe, open_at, close_at, OHLCV; unique(exchange,symbol,timeframe,open_at) |
| features | candle_id, feature_version, values JSONB; unique(candle_id,feature_version) |
| models | id, artifact_hash, trained_until, feature_version, label_version, metadata |
| predictions | id, model_id, candle_id, predicted_at, target_at, reference_price, p_up, selected; unique(model_id,candle_id) |
| outcomes | prediction_id PK, actual_close, actual_label, settled_at, correct |
| experiments | id, config_hash, data_hash, commit_sha, metrics, started_at |
| paper_accounts | id, base_currency, starting_cash, cash |
| paper_orders / fills | order_id, event_id, status, side, qty, price, fee, timestamps |
| equity_snapshots | account_id, timestamp, equity, cash, drawdown |
| notification_outbox | event_key UNIQUE, channel, payload, status, attempts, next_attempt_at, sent_at |

ใช้ timestamptz และ numeric สำหรับราคา/ยอดเงิน; foreign keys และ transactions สำหรับ ledger/settlement/outbox

## 14. Suggested CLI & config

```bash
# ตัวอย่าง interface ที่ต้องพัฒนา ไม่ใช่คำสั่งที่มีอยู่แล้ว
qtrs import --symbol BTCUSDT --interval 15m --from 2022-01-01
qtrs features build --version v1
qtrs backtest --strategy ema --config configs/research.yaml
python -m research.train --config configs/research.yaml
qtrs evaluate --run-id RUN_ID
qtrs worker --mode research
qtrs paper --config configs/research.yaml
```

```yaml
market:
  exchange: binance_public
  symbol: BTCUSDT
  timeframes: [15m, 1h]
prediction:
  interval: 15m
  horizon_bars: 4
  confidence_threshold: 0.80
paper:
  initial_capital_thb: 1000
  max_positions: 1
  risk_per_trade: 0.01
  fee_rate_per_side: 0.001 # สมมติฐานสำหรับทดสอบ ไม่ใช่ค่าธรรมเนียมจริง
  slippage_per_side: 0.0005 # สมมติฐาน
  leverage: 1
  allow_short: false
notification:
  summary_interval: 1h
  daily_report: '00:05'
  timezone: Asia/Bangkok
live_trading:
  enabled: false
```

## 15. Definition of done & ลำดับการทำงาน

| Milestone | Phase | ผลลัพธ์ |
|---|---|---|
| M1 | 0–2 | ข้อมูลและ features เชื่อถือได้ |
| M2 | 3 | Backtest reproducible |
| M3 | 4–5 | โมเดลผ่านการวัดแบบไม่รั่วข้อมูล หรือมีข้อสรุปว่าไม่ผ่าน |
| M4 | 6 | Live research และ Discord ทำงานได้ |
| M5 | 7–8 | Paper trading + รายงาน GO/NO-GO |

ประมาณการวันเป็น effort คร่าว ๆ สำหรับวางแผน ไม่ใช่กำหนดส่ง; ช่วง paper trading ต้องใช้เวลาตามปฏิทินและอาจนานกว่านี้หากสัญญาณน้อย

**เริ่มวันนี้:** ทำ Phase 0 และ REST collector ของ Phase 1 ให้ดึง 1,000 แท่ง บันทึก PostgreSQL แล้วรันซ้ำโดยไม่เกิด duplicate. ยังไม่ต้องทำ UI หรือ AI

## References

- [Binance public data](https://github.com/binance/binance-public-data)
- [Market data only API](https://github.com/binance/binance-spot-api-docs/blob/master/faqs/market_data_only.md)
- [WebSocket streams](https://github.com/binance/binance-spot-api-docs/blob/master/web-socket-streams.md)
- [Discord webhooks](https://docs.discord.com/developers/resources/webhook)
