# Discord webhook setup (QTRS research notifications)

ใช้ webhook สำหรับแจ้งผลวิจัยเท่านั้น เช่น `RESEARCH SIGNAL`, สรุปรายชั่วโมง และรายงานรายวันตาม Asia/Bangkok

อย่าใส่ URL ของ webhook ลงในรีโป ตัวอย่างคำสั่ง หรือประวัติแชตที่ถูกบันทึกเป็นไฟล์งาน

การส่งจริงอยู่ใน Phase 6 (outbox + retry) เอกสารนี้เป็นคู่มือตั้งค่าและความปลอดภัยของ secret

## สร้าง webhook

1. เปิดเซิร์ฟเวอร์ Discord แล้วเข้าช่องที่จะรับรายงานวิจัย
2. เปิดการตั้งค่าช่อง แล้วไปที่ Integrations
3. สร้าง Webhook ตั้งชื่อให้รู้ว่าเป็นขาออกของ QTRS research
4. คัดลอก URL แล้วเก็บในตัวแปรสภาพแวดล้อม `DISCORD_WEBHOOK_URL` ของเครื่องหรือของตัวรัน
5. จำกัดสิทธิ์ของ webhook ไว้ที่ช่องนั้น

URL มีรูปแบบ `https://discord.com/api/webhooks/<id>/<token>` ค่า `<token>` คือความลับ ถ้าหลุดให้ลบ webhook แล้วสร้างใหม่

## สิ่งที่ส่ง (Phase 6+)

ส่งเป็น `POST` ไปที่ค่าของ `DISCORD_WEBHOOK_URL` ด้วย `Content-Type: application/json`

- ใช้ข้อความ `RESEARCH SIGNAL` สำหรับสัญญาณที่ยังไม่ validated ไม่ใช้คำว่า BUY เป็นคำสั่งซื้อขาย
- สรุปรายวันส่งเวลา 00:05 Asia/Bangkok
- ใช้ `event_key` ใน notification outbox เพื่อกัน duplicate ทางตรรกะ
- ไม่ส่ง trading API key และไม่ส่ง URL ของ webhook ปนในเนื้อข้อความ

## ตัวอย่างคำขอ

แทนที่ URL ด้วยค่าจากสภาพแวดล้อมตอนรันจริง อย่าเขียน URL จริงลงไฟล์นี้

```bash
curl -X POST "$DISCORD_WEBHOOK_URL" \
  -H "Content-Type: application/json" \
  -d '{"content":"RESEARCH SIGNAL\nBTCUSDT 15m\np_up=0.00 selected=false\nevent_key: example"}'
```

## เมื่อส่งไม่ผ่าน

| อาการ | สิ่งที่ตรวจ |
| --- | --- |
| ไม่มีข้อความในช่อง | outbox ยังไม่ถึงสถานะส่ง หรือ worker ไม่ได้รัน |
| HTTP 401 หรือ 404 | URL ถูกหมุนหรือถูกลบแล้ว สร้าง webhook ใหม่แล้วอัปเดตตัวแปรสภาพแวดล้อม |
| HTTP 429 | ส่งถี่เกินขีดของ Discord หน่วงแล้วส่งใหม่ผ่าน outbox |

Live trading ต้องปิดเสมอ (`LIVE_TRADING_ENABLED=false`) webhook นี้ไม่ใช่ช่องสั่งซื้อขายจริง
