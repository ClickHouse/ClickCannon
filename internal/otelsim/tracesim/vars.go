package tracesim

import (
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/rnd"
)

// request holds the values one user request carries through its trace: the
// ids and amounts that URLs and log lines mention. A value is made the first
// time it is asked for and is then the same everywhere in the trace, so the
// order a checkout log mentions is the order the payment log charges.
type request struct {
	seed uint64
	vals []varValue
}

type varValue struct {
	name  string
	value string
}

func (r *request) reset(seed uint64) {
	r.seed = seed
	r.vals = r.vals[:0]
}

// get returns the request's value for a variable.
func (r *request) get(name string) string {
	for i := range r.vals {
		if r.vals[i].name == name {
			return r.vals[i].value
		}
	}
	v := makeVar(name, rnd.Mix(r.seed, rnd.Hash("var", name)))
	r.vals = append(r.vals, varValue{name: name, value: v})
	return v
}

// lookup is get in the shape the template engine wants.
func (r *request) lookup(name string) (string, bool) { return r.get(name), true }

// skewed picks one of n things, favouring the first: a few users, products
// and searches account for most of the traffic.
func skewed(h uint64, n int) int {
	u := rnd.Unit(h)
	return int(u * u * float64(n))
}

func hexOf(h uint64, n int) string {
	r := rnd.New(h)
	return r.HexString(n)
}

var searchQueries = []string{
	"running shoes", "wireless headphones", "coffee grinder", "office chair", "usb-c cable",
	"rain jacket", "yoga mat", "desk lamp", "water bottle", "backpack", "mechanical keyboard",
	"standing desk", "bluetooth speaker", "cast iron pan", "hiking boots", "phone case",
	"espresso machine", "noise cancelling", "trail mix", "wool socks", "monitor arm",
	"laptop sleeve", "air fryer", "kids bike", "garden hose", "smart watch", "tent 2 person",
	"reading glasses", "gift card", "winter gloves",
}

// makeVar makes the value of a request variable from a hash. The names the
// built-in topology uses get values that look the part; any other name ending
// in _id gets an opaque id, and anything else a small number.
func makeVar(name string, h uint64) string {
	switch name {
	case "user_id":
		return strconv.Itoa(100000 + skewed(h, 20000))
	case "session_id", "cart_id":
		x := hexOf(h, 32)
		return x[:8] + "-" + x[8:12] + "-4" + x[13:16] + "-a" + x[17:20] + "-" + x[20:32]
	case "order_id":
		return "ord_" + hexOf(h, 12)
	case "payment_id":
		return "pay_" + hexOf(h, 16)
	case "conversation_id":
		return "conv_" + hexOf(h, 12)
	case "sku":
		s := strconv.Itoa(10000 + skewed(h, 1500))
		return "SKU-" + s
	case "id", "product_id":
		return strconv.Itoa(1000 + skewed(h, 6000))
	case "n":
		return strconv.Itoa(1 + int(h%5))
	case "amount":
		cents := 499 + int(rnd.Spread(h, 0.8)*3500)
		return strconv.Itoa(cents/100) + "." + twoDigits(cents%100)
	case "score":
		return "0." + twoDigits(int(rnd.Unit(h)*rnd.Unit(rnd.Mix(h, 3))*100))
	case "query":
		return searchQueries[skewed(h, len(searchQueries))]
	}
	if strings.HasSuffix(name, "_id") {
		return hexOf(h, 12)
	}
	return strconv.Itoa(1 + int(h%100))
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}
