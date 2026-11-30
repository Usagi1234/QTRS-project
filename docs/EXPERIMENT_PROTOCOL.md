# Experiment protocol

กำหนดก่อนรันทดลองหรือดูผล เพื่อกันการปรับเกณฑ์หลังเห็นตัวเลข

## Versioning

| Artifact | Field | Rule |
|---|---|---|
| Research config | `config_version` in `configs/research.yaml` | เปลี่ยนเมื่อแก้สมมติฐานหรือพารามิเตอร์ที่กระทบผล |
| Feature set | `feature_version` | เปลี่ยนเมื่อชุดตัวแปรเข้าโมเดลเปลี่ยน |
| Labels | `label_version` | เปลี่ยนเมื่อนิยาม `y` หรือ economic label เปลี่ยน |
| Model | artifact hash + metadata ในตาราง `models` | หนึ่ง artifact ต่อหนึ่งชุด train ที่บันทึกได้ |

ทุก experiment ต้องบันทึก `config_hash`, `data_hash`, `commit_sha` และ `started_at`

## Time rules

- เก็บและประมวลผลเวลาภายในระบบเป็น UTC (`timestamptz`)
- รายงานและตารางเวลาแจ้งเตือนใช้ Asia/Bangkok
- แบ่ง train / validation / final test ตามเวลาเท่านั้น ห้าม random shuffle
- ล็อก threshold บน validation ก่อนแตะ final test

## Safety

- `live_trading.enabled` ต้องเป็น `false`
- ไม่มี execution adapter จริงในขอบเขต research
- Virtual capital เท่านั้น; เงินจริง 0 บาท

## Decision rule

1. เขียนสมมติฐานและ metric ที่จะใช้ตัดสินก่อนรัน
2. รันตาม config ที่ล็อกไว้
3. บันทึกผลลง `experiments`
4. ถ้าไม่ผ่านเกณฑ์ ให้ปรับสมมติฐานในรอบใหม่ ไม่ลดเกณฑ์เพื่อบังคับไปเงินจริง
