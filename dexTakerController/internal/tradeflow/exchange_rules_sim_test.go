package tradeflow_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"dexTakerController/internal/db"
)

// buyReply is what the simulated exchange does with one purchase.
type buyReply int

const (
	buysAll       buyReply = iota
	buysHalf               // closed after half was bought
	buysHalfOddly          // the same, with the final status the exchange uses for a failed order
	buysMost               // closed with less missing than the smallest transfer
	buysAlmostAll          // closed with less missing than the smallest order
	buysTooLittle          // closed after less than the smallest hedge was bought
	buysNothing            // accepted, then closed without a fill
	refusesBuy             // explicit rejection, e.g. not enough balance
	buysNoReply            // all bought, but the connection drops before the reply
	halfNoReply            // half bought, but the connection drops before the reply
	losesBuy               // the connection drops and nothing was bought
)

// hedgeReply is what the simulated exchange does with one hedge order.
type hedgeReply int

const (
	fills        hedgeReply = iota
	refuses                 // explicit rejection, e.g. not enough margin
	closesEmpty             // accepted, then closed without a fill
	emptyNoReply            // the same, but the connection drops before the reply
	fillsPartly             // closed after 40% was filled
	staysOpen               // accepted and still working
	hidesAmount             // closed, but the reply does not say how much was filled
	fillsNoReply            // filled, but the connection drops before the reply
	losesOrder              // the connection drops and nothing was opened
)

// transferReply is what the simulated exchange does with one transfer.
type transferReply int

const (
	sends        transferReply = iota
	refusesSend                // explicit rejection, e.g. not enough balance
	sendsNoReply               // sent, but the connection drops before the reply
	losesSend                  // the connection drops and nothing was sent
)

type simTransfer struct{ id, clientID, amount string }

type simOrder struct {
	id, clientID string
	quantity     float64
	filled       float64
	status       string // open, filled, cancelled
	odd          bool   // uses the exchange's other final status
	noAmount     bool
	old          bool // closed more than a few seconds ago
}

// simExchange answers like Binance, Kraken and Coinbase, each on its own paths.
// All three share this one state, so a case means the same on every exchange.
type simExchange struct {
	t    *testing.T
	name string
	url  string

	mu sync.Mutex
	// Purchase
	buyReplies []buyReply // one per order; the last one repeats
	buysSent   int        // purchases that reached the exchange
	buys       []*simOrder
	ask        float64 // price of one BTC
	askLater   float64 // price after the first purchase, if it changes
	refill     bool    // the BTC fills our wallet again, so there is no hedge and the rest may be bought later
	// Hedge
	replies  []hedgeReply // one per order; the last one repeats
	sent     int          // hedge orders that reached the exchange
	orders   []*simOrder
	position float64
	// Transfer
	transferReplies []transferReply // one per transfer; the last one repeats
	transfersSent   int             // transfers that reached the exchange
	transfers       []simTransfer
	// Faults
	positionFaults int  // failed position reads after the purchase
	outage         bool // hedge lookups fail once a hedge order was sent
	unlisted       bool // the exchange does not list the hedge yet
	noPrices       bool // prices and trading rules are not readable
	buyOutage      bool // purchase lookups fail
	transferFaults int  // failed checks before the transfer is sent
	hideTransfers  bool // the exchange does not list the transfer yet
	// The DEX, for trades without a hedge
	onTake     func()
	dexProblem string // why the DEX ended the trade
	dexSilent  bool   // the DEX does not answer
}

// taken runs when the DEX gets our BTC.
func (x *simExchange) taken() {
	if x.onTake != nil {
		x.set(x.onTake)
		x.onTake = nil
	}
}

func (x *simExchange) sale() (problem string, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.dexSilent {
		return "", errors.New("connection refused")
	}
	return x.dexProblem, nil
}

func newSimExchange(t *testing.T, name string) *simExchange {
	x := &simExchange{t: t, name: name, ask: 49900, buyReplies: []buyReply{buysAll}, replies: []hedgeReply{fills}, transferReplies: []transferReply{sends}}
	server := httptest.NewServer(x)
	t.Cleanup(server.Close)
	x.url = server.URL
	return x
}

func (x *simExchange) set(change func()) {
	x.mu.Lock()
	defer x.mu.Unlock()
	change()
}

// timePasses moves past the few seconds for which Kraken lists closed orders.
func (x *simExchange) timePasses() {
	for _, o := range x.orders {
		o.old = o.old || o.status != "open"
	}
}

// fillOpenOrders completes working orders, as a slow market would.
func (x *simExchange) fillOpenOrders() {
	for _, o := range x.orders {
		if o.status == "open" {
			o.status, o.filled = "filled", o.quantity
			x.position += o.quantity
		}
	}
}

func (x *simExchange) bought() (sum float64) {
	for _, o := range x.buys {
		sum += o.filled
	}
	return sum
}

// placeBuy returns nil when the purchase is refused.
func (x *simExchange) placeBuy(clientID string, quantity float64) (order *simOrder, dropped bool) {
	reply := x.buyReplies[min(x.buysSent, len(x.buyReplies)-1)]
	x.buysSent++
	if len(x.buys) > 0 && !x.refill {
		x.t.Errorf("BTC was bought twice")
	}
	for _, o := range x.buys {
		if o.clientID == clientID {
			x.t.Errorf("purchase ID %s was sent twice", clientID)
		}
	}
	if x.askLater > 0 {
		x.ask = x.askLater
	}
	switch reply {
	case refusesBuy:
		return nil, false
	case losesBuy:
		return nil, true
	}
	part := map[buyReply]float64{buysHalf: .5, buysHalfOddly: .5, halfNoReply: .5, buysTooLittle: .005, buysNothing: 0}
	o := &simOrder{id: strconv.Itoa(123 + len(x.buys)), clientID: clientID, quantity: quantity, filled: quantity, status: "filled", odd: reply == buysHalfOddly}
	if share, ok := part[reply]; ok {
		o.status, o.filled = "cancelled", math.Round(quantity*share*1e5)/1e5
	}
	if missing, ok := map[buyReply]float64{buysMost: .0005, buysAlmostAll: .00005}[reply]; ok {
		o.status, o.filled = "cancelled", math.Round((quantity-missing)*1e5)/1e5
	}
	x.buys = append(x.buys, o)
	return o, reply == buysNoReply || reply == halfNoReply
}

func (x *simExchange) findBuy(id, clientID string) *simOrder {
	for _, o := range x.buys {
		if (id != "" && o.id == id) || (id == "" && o.clientID == clientID) {
			return o
		}
	}
	return nil
}

func (x *simExchange) price() string { return strconv.FormatFloat(x.ask, 'f', 1, 64) }

// placeHedge returns nil when the order is refused. dropped means the caller
// must close the connection instead of replying.
func (x *simExchange) placeHedge(clientID string, quantity float64) (order *simOrder, dropped bool) {
	reply := x.replies[min(x.sent, len(x.replies)-1)]
	x.sent++
	for _, o := range x.orders {
		if o.clientID == clientID {
			x.t.Errorf("hedge ID %s was sent twice", clientID)
		}
	}
	if reply == refuses {
		return nil, false
	}
	if reply == losesOrder {
		return nil, true
	}
	o := &simOrder{id: strconv.Itoa(701 + len(x.orders)), clientID: clientID, quantity: quantity, status: "filled", filled: quantity}
	switch reply {
	case closesEmpty, emptyNoReply:
		o.status, o.filled = "cancelled", 0
	case fillsPartly:
		o.status, o.filled = "cancelled", math.Round(quantity*.4*1e4)/1e4
	case staysOpen:
		o.status, o.filled = "open", 0
	case hidesAmount:
		o.status, o.filled, o.noAmount = "cancelled", 0, true
	}
	x.orders = append(x.orders, o)
	x.position += o.filled
	return o, reply == fillsNoReply || reply == emptyNoReply
}

// placeTransfer returns nil when the transfer is refused.
func (x *simExchange) placeTransfer(clientID, amount string) (transfer *simTransfer, dropped bool) {
	reply := x.transferReplies[min(x.transfersSent, len(x.transferReplies)-1)]
	x.transfersSent++
	if !x.refill && x.position < .01-1e-8 {
		x.t.Errorf("BTC was sent with only %.5f BTC hedged", x.position)
	}
	switch reply {
	case refusesSend:
		return nil, false
	case losesSend:
		return nil, true
	}
	x.transfers = append(x.transfers, simTransfer{fmt.Sprintf("send-%d", x.transfersSent), clientID, amount})
	return &x.transfers[len(x.transfers)-1], reply == sendsNoReply
}

func (x *simExchange) listedTransfers() []simTransfer {
	if x.hideTransfers {
		return nil
	}
	return x.transfers
}

func (x *simExchange) findHedge(id, clientID string) *simOrder {
	for _, o := range x.orders {
		if !x.unlisted && ((id != "" && o.id == id) || (id == "" && o.clientID == clientID)) {
			return o
		}
	}
	return nil
}

func (x *simExchange) visiblePosition() float64 {
	if x.unlisted {
		return 0
	}
	return x.position
}

func drop(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

func btc(v float64) string { return strconv.FormatFloat(v, 'f', 8, 64) }

func (x *simExchange) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x.mu.Lock()
	defer x.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	raw, _ := io.ReadAll(r.Body)
	in := r.URL.Query()
	var body map[string]any
	if json.Unmarshal(raw, &body) == nil {
		for k, v := range body {
			in.Set(k, fmt.Sprint(v))
		}
	} else if form, err := url.ParseQuery(string(raw)); err == nil {
		for k, v := range form {
			in[k] = v
		}
	}
	positionRead := strings.HasSuffix(r.URL.Path, "/positionRisk") || strings.HasSuffix(r.URL.Path, "/openpositions") || strings.HasSuffix(r.URL.Path, "/positions")
	hedgeLookup := positionRead || r.URL.Path == "/derivatives/api/v3/orders/status" || (r.Method == http.MethodGet && (r.URL.Path == "/fapi/v1/order" || strings.HasPrefix(r.URL.Path, "/api/v1/orders/")))
	fault := x.outage && x.sent > 0 && hedgeLookup
	if positionRead && len(x.buys) > 0 && x.positionFaults > 0 {
		x.positionFaults--
		fault = true
	}
	beforeTransfer := r.URL.Path == "/sapi/v1/capital/config/getall" || r.URL.Path == "/0/private/WithdrawAddresses" || r.URL.Path == "/api/v3/brokerage/accounts"
	if beforeTransfer && (x.position > 0 || x.refill && x.bought() > 0) && x.transferFaults > 0 {
		x.transferFaults--
		fault = true
	}
	switch path := r.URL.Path; {
	case path == "/api/v3/exchangeInfo" || path == "/api/v3/ticker/bookTicker" || strings.HasPrefix(path, "/0/public/") ||
		path == "/api/v3/brokerage/products/BTC-EUR" || path == "/api/v3/brokerage/best_bid_ask":
		fault = fault || x.noPrices
	case r.Method == http.MethodGet && (path == "/api/v3/order" || path == "/api/v3/myTrades") || strings.HasSuffix(path, "Orders") ||
		strings.HasPrefix(path, "/api/v3/brokerage/orders/historical/"):
		fault = fault || x.buyOutage
	}
	if fault {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"code":-1001,"msg":"Internal error; unable to process your request. Please try again."}`)
		return
	}
	var reply any
	switch {
	case strings.HasPrefix(r.URL.Path, "/0/") || strings.HasPrefix(r.URL.Path, "/derivatives/") || strings.HasPrefix(r.URL.Path, "/api/auth/"):
		reply = x.kraken(w, r, in)
	case strings.HasPrefix(r.URL.Path, "/api/v3/brokerage/") || strings.HasPrefix(r.URL.Path, "/api/v1/") || strings.HasPrefix(r.URL.Path, "/v2/"):
		reply = x.coinbase(w, r, in, body)
	default:
		reply = x.binance(w, r, in)
	}
	if reply != nil {
		if err := json.NewEncoder(w).Encode(reply); err != nil {
			x.t.Error(err)
		}
	}
}

type obj = map[string]any

func (x *simExchange) unexpected(w http.ResponseWriter, r *http.Request) any {
	x.t.Errorf("unexpected %s request: %s %s", x.name, r.Method, r.URL.Path)
	w.WriteHeader(http.StatusNotFound)
	return obj{"error": "unknown path"}
}

func (x *simExchange) binance(w http.ResponseWriter, r *http.Request, in url.Values) any {
	fail := func(code int, msg string) any {
		w.WriteHeader(http.StatusBadRequest)
		return obj{"code": code, "msg": msg}
	}
	switch r.URL.Path {
	case "/api/v3/exchangeInfo":
		return obj{"symbols": []obj{{"symbol": "BTCEUR", "status": "TRADING", "filters": []obj{
			{"filterType": "LOT_SIZE", "minQty": "0.00001", "maxQty": "100", "stepSize": "0.00001"},
			{"filterType": "PRICE_FILTER", "tickSize": "0.01"}, {"filterType": "NOTIONAL", "minNotional": "5"}}}}}
	case "/sapi/v1/capital/config/getall":
		return []obj{{"coin": "BTC", "withdrawAllEnable": true, "networkList": []obj{{"network": "BTC", "withdrawEnable": true, "busy": false,
			"withdrawMin": "0.001", "withdrawMax": "10", "withdrawIntegerMultiple": "0.00000001", "withdrawFee": "0.00001"}}}}
	case "/sapi/v1/capital/withdraw/apply":
		sent, dropped := x.placeTransfer(in.Get("withdrawOrderId"), in.Get("amount"))
		if dropped {
			drop(w)
			return nil
		}
		if sent == nil {
			return fail(-4026, "The user has insufficient balance available")
		}
		return obj{"id": sent.id}
	case "/sapi/v1/capital/withdraw/history":
		rows := []obj{}
		for _, sent := range x.listedTransfers() {
			if sent.clientID == in.Get("withdrawOrderId") {
				rows = append(rows, obj{"id": sent.id, "amount": sent.amount, "coin": "BTC", "network": "BTC", "status": 4, "withdrawOrderId": sent.clientID})
			}
		}
		return rows
	case "/sapi/v1/localentity/questionnaire-requirements":
		return obj{"questionnaireCountryCode": "NIL"}
	case "/api/v3/ticker/bookTicker":
		return obj{"symbol": "BTCEUR", "askPrice": x.price(), "askQty": "2", "bidPrice": "49000", "bidQty": "1"}
	case "/api/v3/account":
		return obj{"uid": 4242, "canTrade": true, "canWithdraw": true, "canDeposit": true, "balances": []obj{{"asset": "EUR", "free": "10000", "locked": "0"}}}
	case "/api/v3/order", "/api/v3/myTrades":
		o := x.findBuy(in.Get("orderId"), in.Get("origClientOrderId"))
		if r.Method == http.MethodPost {
			quantity, _ := strconv.ParseFloat(in.Get("quantity"), 64)
			var dropped bool
			if o, dropped = x.placeBuy(in.Get("newClientOrderId"), quantity); dropped {
				drop(w)
				return nil
			}
			if o == nil {
				return fail(-2010, "Account has insufficient balance for requested action.")
			}
		}
		if o == nil {
			return fail(-2013, "Order does not exist.")
		}
		id, _ := strconv.Atoi(o.id)
		trades := []obj{}
		if o.filled > 0 {
			trades = append(trades, obj{"price": "49900.00", "qty": btc(o.filled), "commission": "0", "commissionAsset": "EUR", "tradeId": id, "isBuyer": true, "symbol": "BTCEUR", "orderId": id, "id": id})
		}
		if r.URL.Path == "/api/v3/myTrades" {
			return trades
		}
		status := map[string]string{"filled": "FILLED", "cancelled": "EXPIRED"}[o.status]
		if o.odd {
			status = "EXPIRED_IN_MATCH"
		}
		return obj{"symbol": "BTCEUR", "orderId": id, "clientOrderId": o.clientID, "side": "BUY", "origQty": btc(o.quantity), "status": status,
			"executedQty": btc(o.filled), "cummulativeQuoteQty": btc(o.filled * 49900), "fills": trades}
	case "/fapi/v1/positionSide/dual":
		return obj{"dualSidePosition": false}
	case "/fapi/v1/multiAssetsMargin":
		return obj{"multiAssetsMargin": false}
	case "/fapi/v1/exchangeInfo":
		return obj{"symbols": []obj{{"symbol": "BTCUSDT", "status": "TRADING", "filters": []obj{
			{"filterType": "LOT_SIZE", "minQty": "0.001", "maxQty": "100", "stepSize": "0.001"}, {"filterType": "MIN_NOTIONAL", "notional": "50"}}}}}
	case "/fapi/v1/premiumIndex":
		return obj{"symbol": "BTCUSDT", "markPrice": "60000"}
	case "/fapi/v3/balance":
		return []obj{{"asset": "USDT", "availableBalance": "1000"}}
	case "/fapi/v1/openOrders", "/fapi/v1/openAlgoOrders":
		return []obj{}
	case "/fapi/v1/marginType":
		return obj{"code": 200, "msg": "success"}
	case "/fapi/v1/leverage":
		leverage, _ := strconv.Atoi(in.Get("leverage"))
		return obj{"symbol": "BTCUSDT", "leverage": leverage, "maxNotionalValue": "1000000"}
	case "/fapi/v3/positionRisk":
		if p := x.visiblePosition(); p != 0 {
			return []obj{{"symbol": "BTCUSDT", "positionAmt": btc(-p), "entryPrice": "60000"}}
		}
		return []obj{}
	case "/fapi/v1/order":
		o := x.findHedge(in.Get("orderId"), in.Get("origClientOrderId"))
		if r.Method == http.MethodPost {
			quantity, _ := strconv.ParseFloat(in.Get("quantity"), 64)
			var dropped bool
			if o, dropped = x.placeHedge(in.Get("newClientOrderId"), quantity); dropped {
				drop(w)
				return nil
			}
			if o == nil {
				return fail(-2019, "Margin is insufficient.")
			}
		}
		if o == nil {
			return fail(-2013, "Order does not exist.")
		}
		id, _ := strconv.Atoi(o.id)
		out := obj{"orderId": id, "clientOrderId": o.clientID, "symbol": "BTCUSDT", "side": "SELL", "origQty": btc(o.quantity),
			"status": map[string]string{"open": "NEW", "filled": "FILLED", "cancelled": "EXPIRED"}[o.status]}
		if !o.noAmount {
			out["executedQty"] = btc(o.filled)
		}
		return out
	}
	return x.unexpected(w, r)
}

func (x *simExchange) kraken(w http.ResponseWriter, r *http.Request, in url.Values) any {
	ok := func(result any) any { return obj{"error": []string{}, "result": result} }
	spot := func(match func(*simOrder) bool) obj {
		found := obj{}
		for _, o := range x.buys {
			if !match(o) {
				continue
			}
			status := map[string]string{"filled": "closed", "cancelled": "canceled"}[o.status]
			if o.odd {
				status = "expired"
			}
			found["SPOT-"+o.id] = obj{"status": status, "vol": btc(o.quantity), "vol_exec": btc(o.filled), "cost": btc(o.filled * 49900),
				"fee": "0", "price": map[bool]string{true: "49900.0", false: "0"}[o.filled > 0], "cl_ord_id": o.clientID, "oflags": "fciq"}
		}
		return found
	}
	switch r.URL.Path {
	case "/0/public/AssetPairs":
		return ok(obj{"XXBTZEUR": obj{"status": "online", "lot_decimals": 5, "pair_decimals": 1, "ordermin": "0.0001", "costmin": "1.0"}})
	case "/0/public/Ticker":
		return ok(obj{"XXBTZEUR": obj{"a": []string{x.price(), "1", "1.000"}}})
	case "/0/private/WithdrawAddresses":
		return ok([]obj{{"address": "bc1qtest", "asset": "XBT", "method": "Bitcoin", "key": "lnd", "verified": true},
			{"address": "bc1qbisqdesignated", "asset": "XBT", "method": "Bitcoin", "key": "bisq", "verified": true}})
	case "/0/private/Withdraw":
		sent, dropped := x.placeTransfer("", in.Get("amount")) // Kraken takes no ID of ours.
		if dropped {
			drop(w)
			return nil
		}
		if sent == nil {
			return obj{"error": []string{"EFunding:Insufficient funds"}}
		}
		return ok(obj{"refid": sent.id})
	case "/0/private/AddOrder":
		volume, _ := strconv.ParseFloat(in.Get("volume"), 64)
		o, dropped := x.placeBuy(in.Get("cl_ord_id"), volume)
		if dropped {
			drop(w)
			return nil
		}
		if o == nil {
			return obj{"error": []string{"EOrder:Insufficient funds"}}
		}
		return ok(obj{"descr": obj{"order": "buy"}, "txid": []string{"SPOT-" + o.id}})
	case "/0/private/QueryOrders":
		return ok(spot(func(o *simOrder) bool { return "SPOT-"+o.id == in.Get("txid") }))
	case "/0/private/OpenOrders":
		return ok(obj{"open": obj{}})
	case "/0/private/ClosedOrders":
		found := spot(func(o *simOrder) bool { return o.clientID == in.Get("cl_ord_id") })
		return ok(obj{"closed": found, "count": len(found)})
	case "/api/auth/v1/api-keys/v3/check":
		return obj{"apiKey": "kk", "accountUid": "kraken-account", "permissions": obj{"general": "FULL_ACCESS", "transfer": "NO_ACCESS"}}
	case "/derivatives/api/v3/instruments":
		return obj{"result": "success", "instruments": []obj{{"symbol": "PF_XBTUSD", "type": "flexible_futures", "base": "BTC", "quote": "USD",
			"contractSize": 1, "maxPositionSize": 100, "contractValueTradePrecision": 4, "tradeable": true}}}
	case "/derivatives/api/v3/tickers":
		return obj{"result": "success", "tickers": []obj{{"symbol": "PF_XBTUSD", "markPrice": 60000}}}
	case "/derivatives/api/v3/accounts":
		return obj{"result": "success", "accounts": obj{"flex": obj{"type": "multiCollateralMarginAccount", "availableMargin": 1000}}}
	case "/derivatives/api/v3/openpositions":
		positions := []obj{}
		if p := x.visiblePosition(); p != 0 {
			positions = append(positions, obj{"side": "short", "symbol": "PF_XBTUSD", "price": 60000, "size": p})
		}
		return obj{"result": "success", "openPositions": positions}
	case "/derivatives/api/v3/sendorder":
		size, _ := strconv.ParseFloat(in.Get("size"), 64)
		o, dropped := x.placeHedge(in.Get("cliOrdId"), size)
		if dropped {
			drop(w)
			return nil
		}
		if o == nil {
			return obj{"result": "success", "sendStatus": obj{"status": "insufficientAvailableFunds"}}
		}
		return obj{"result": "success", "sendStatus": obj{"status": "placed", "order_id": o.id}}
	case "/derivatives/api/v3/orders/status":
		clean := func(key string) string { return strings.Trim(in.Get(key), `[]"`) }
		o, found := x.findHedge(clean("orderIds"), clean("cliOrdIds")), []obj{}
		// Kraken lists closed orders for about five seconds only.
		if o != nil && !o.old {
			order := obj{"type": "ORDER", "orderId": o.id, "cliOrdId": o.clientID, "symbol": "PF_XBTUSD", "side": "sell", "quantity": o.quantity}
			if !o.noAmount {
				order["filled"] = o.filled
			}
			found = append(found, obj{"order": order, "status": map[string]string{"open": "ENTERED_BOOK", "filled": "FULLY_EXECUTED", "cancelled": "CANCELLED"}[o.status]})
		}
		return obj{"result": "success", "orders": found}
	}
	return x.unexpected(w, r)
}

func (x *simExchange) coinbase(w http.ResponseWriter, r *http.Request, in url.Values, body obj) any {
	spot := func(o *simOrder) obj {
		status := map[string]string{"filled": "FILLED", "cancelled": "CANCELLED"}[o.status]
		if o.odd {
			status = "FAILED"
		}
		return obj{"order_id": o.id, "client_order_id": o.clientID, "status": status, "filled_size": btc(o.filled),
			"average_filled_price": map[bool]string{true: "49900.00", false: "0"}[o.filled > 0], "total_fees": "0"}
	}
	hedge := func(o *simOrder) any {
		if o == nil {
			w.WriteHeader(http.StatusNotFound)
			return obj{"title": "order not found"}
		}
		out := obj{"order_id": o.id, "client_order_id": o.clientID, "side": "SELL", "status": map[string]string{"open": "OPEN", "filled": "FILLED", "cancelled": "CANCELLED"}[o.status]}
		if !o.noAmount {
			out["filled_size"] = btc(o.filled)
		}
		return obj{"order": out}
	}
	path := r.URL.Path
	switch {
	case path == "/api/v3/brokerage/products/BTC-EUR":
		return obj{"product_id": "BTC-EUR", "status": "online", "base_increment": "0.00001", "quote_increment": "0.01", "base_min_size": "0.0001", "quote_min_size": "1.0", "price": x.price()}
	case path == "/api/v3/brokerage/best_bid_ask":
		return obj{"pricebooks": []obj{{"product_id": "BTC-EUR", "asks": []obj{{"price": x.price()}}}}}
	case path == "/api/v3/brokerage/accounts":
		return obj{"accounts": []obj{{"uuid": "btc-account", "currency": "BTC", "active": true, "ready": true}}}
	case path == "/v2/accounts/btc-account/transactions" && r.Method == http.MethodPost:
		sent, dropped := x.placeTransfer(in.Get("idem"), in.Get("amount"))
		if dropped {
			drop(w)
			return nil
		}
		if sent == nil {
			w.WriteHeader(http.StatusBadRequest)
			return obj{"errors": []obj{{"id": "validation_error", "message": "You don't have that much."}}}
		}
		return obj{"data": obj{"id": sent.id, "type": "send", "status": "pending"}}
	case path == "/v2/accounts/btc-account/transactions":
		rows := []obj{}
		for _, sent := range x.listedTransfers() {
			rows = append(rows, obj{"id": sent.id, "type": "send", "status": "pending", "idem": sent.clientID})
		}
		return obj{"data": rows}
	case path == "/api/v3/brokerage/orders":
		config, _ := body["order_configuration"].(map[string]any)
		limit, _ := config["limit_limit_ioc"].(map[string]any)
		size, _ := strconv.ParseFloat(fmt.Sprint(limit["base_size"]), 64)
		o, dropped := x.placeBuy(in.Get("client_order_id"), size)
		if dropped {
			drop(w)
			return nil
		}
		if o == nil {
			return obj{"success": false, "error_response": obj{"error": "INSUFFICIENT_FUND", "message": "Insufficient balance in source account"}}
		}
		return obj{"success": true, "success_response": obj{"order_id": o.id, "product_id": "BTC-EUR", "side": "BUY"}}
	case path == "/api/v3/brokerage/orders/historical/batch":
		rows := []obj{}
		for _, o := range x.buys {
			rows = append(rows, spot(o))
		}
		return obj{"orders": rows}
	case strings.HasPrefix(path, "/api/v3/brokerage/orders/historical/"):
		o := x.findBuy(strings.TrimPrefix(path, "/api/v3/brokerage/orders/historical/"), "")
		if o == nil {
			w.WriteHeader(http.StatusNotFound)
			return obj{"error": "NOT_FOUND"}
		}
		return obj{"order": spot(o)}
	case path == "/api/v1/portfolios":
		return []obj{{"portfolio_uuid": "uuid-1"}}
	case path == "/api/v1/portfolios/uuid-1/summary":
		return obj{"buying_power": "1000.00"}
	case path == "/api/v1/portfolios/uuid-1/positions":
		if p := x.visiblePosition(); p != 0 {
			return []obj{{"symbol": "BTC-PERP", "net_size": btc(-p)}}
		}
		return []obj{}
	case path == "/api/v1/instruments/BTC-PERP":
		return obj{"symbol": "BTC-PERP", "trading_state": "TRADING", "base_increment": "0.0001", "min_size": "0.0001"}
	case path == "/api/v1/instruments/BTC-PERP/quote":
		return obj{"mark_price": "60000.00"}
	case path == "/api/v1/orders" && r.Method == http.MethodPost:
		size, _ := strconv.ParseFloat(in.Get("size"), 64)
		o, dropped := x.placeHedge(in.Get("client_order_id"), size)
		if dropped {
			drop(w)
			return nil
		}
		if o == nil {
			w.WriteHeader(http.StatusBadRequest)
			return obj{"title": "insufficient margin"}
		}
		return hedge(o)
	case strings.HasPrefix(path, "/api/v1/orders/client-order-id/"):
		return hedge(x.findHedge("", strings.TrimPrefix(path, "/api/v1/orders/client-order-id/")))
	case strings.HasSuffix(path, "/fills"):
		return obj{"fills": []obj{}}
	case strings.HasPrefix(path, "/api/v1/orders/"):
		return hedge(x.findHedge(strings.TrimPrefix(path, "/api/v1/orders/"), ""))
	}
	return x.unexpected(w, r)
}

// simKeys holds one account per exchange. Coinbase uses separate keys for
// trading BTC and for futures.
type simKeys struct{ coinbasePEM string }

func newSimKeys(t *testing.T) simKeys {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return simKeys{string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: raw}))}
}

func (k simKeys) GetActiveAPIKeysForProvider(_ context.Context, provider string) ([]db.APIKey, error) {
	secret := base64.StdEncoding.EncodeToString([]byte("simulation-secret"))
	all := json.RawMessage(`{"spot_trading":"granted","withdraw":"granted","hedge_positions":"granted"}`)
	if !strings.EqualFold(provider, "coinbase") {
		return []db.APIKey{{ID: 1, APIKey: "simulation-key", APISecret: secret, Permissions: all}}, nil
	}
	return []db.APIKey{
		{ID: 1, APIKey: "spot-key", APISecret: k.coinbasePEM, Permissions: json.RawMessage(`{"spot_trading":"granted","withdraw":"granted","hedge_positions":"denied"}`)},
		{ID: 2, APIKey: "futures-key", APISecret: secret, Passphrase: "pass", Permissions: json.RawMessage(`{"spot_trading":"denied","withdraw":"denied","hedge_positions":"granted"}`)},
	}, nil
}

func (simKeys) GetWithdrawalBeneficiary(context.Context) (string, string, error) {
	return "Test Owner", "DE", nil
}

func (simKeys) GetTransactionsByCEX(string) ([]db.Transaction, error) { return nil, nil }
