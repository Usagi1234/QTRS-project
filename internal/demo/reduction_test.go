package demo

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
)

func TestReductionConditionalChild(t *testing.T) {
	for _, mode := range []string{"valid", "missing", "wrong-id", "wrong-symbol", "wrong-side", "not-reducing", "excess"} {
		t.Run(mode, func(t *testing.T) {
			f := newOrderFixture(t)
			c, err := NewLoopbackClientForTest(f.srv.URL, testCreds())
			if err != nil {
				t.Fatal(err)
			}
			o, err := NewOrderClient(c, "XAUUSDT", Activation{})
			if err != nil {
				t.Fatal(err)
			}
			child := "73"
			if mode == "missing" {
				child = ""
			}
			f.on("GET", PathAlgoOrder, fmt.Sprintf(`{"algoId":42,"clientAlgoId":"qtrs-long-1-stop","symbol":"XAUUSDT","algoStatus":"FINISHED","actualOrderId":"%s","quantity":"0.014","side":"SELL","orderType":"STOP_MARKET","reduceOnly":true}`, child))
			symbol, side, qty, id, reduce := "XAUUSDT", "SELL", "0.007", 73, true
			switch mode {
			case "wrong-id":
				id++
			case "wrong-symbol":
				symbol = "BTCUSDT"
			case "wrong-side":
				side = "BUY"
			case "not-reducing":
				reduce = false
			case "excess":
				qty = "0.015"
			}
			f.on(http.MethodGet, PathOrder, fmt.Sprintf(`{"orderId":%d,"symbol":"%s","side":"%s","reduceOnly":%t,"status":"EXPIRED","origQty":"0.014","executedQty":"%s"}`, id, symbol, side, reduce, qty))
			rep, found, err := o.OrderByClientID(context.Background(), "qtrs-long-1-stop")
			if o.Mutations != 0 {
				t.Fatal("mutation")
			}
			if mode != "valid" {
				if err == nil || found {
					t.Fatal("unverified child")
				}
				return
			}
			if err != nil || !found || rep.OrderID != 42 || rep.ExecutionID != 73 || rep.ExecutedQty != "0.007" || len(f.Requests) != 2 {
				t.Fatal(err, rep)
			}
			q, err := url.ParseQuery(f.Requests[1].RawQuery)
			if err != nil || q.Get("symbol") != "XAUUSDT" || q.Get("orderId") != "73" {
				t.Fatal("child request binding")
			}
		})
	}
}
