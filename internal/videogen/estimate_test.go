package videogen

import "testing"

func TestRequestSpecificationEstimate(t *testing.T) {
	for _, x := range []struct {
		task   Task
		frame  Dimensions
		meter  string
		tokens int64
	}{
		{Task{}, Dimensions{}, "480_720", 108000},
		{Task{Ratio: "adaptive", Duration: 8}, Dimensions{300, 300}, "480_720", 172800},
		{Task{Resolution: "1080p", Ratio: "16:9", Duration: 6}, Dimensions{300, 300}, "1080", 291600},
		{Task{Resolution: "4K", Ratio: "9:16", Duration: 5}, Dimensions{}, "4k", 972000},
	} {
		m, q := Estimate(x.task, x.frame)
		if m != "ark.seedance25."+x.meter+".text" || q != x.tokens {
			t.Fatalf("%+v: %s %d", x, m, q)
		}
	}
}

func TestRequestSpecificationFlags(t *testing.T) {
	req := Request{Prompt: "a pencil --rs 1080p --rt 16:9 --dur 6 --wm true"}
	spec := req.BillingSpec()
	meter, qty := Estimate(spec, Dimensions{})
	if meter != "ark.seedance25.1080.text" || qty != 291600 {
		t.Fatalf("did not retain original request spec: %+v %s %d", spec, meter, qty)
	}
	meter, qty = Estimate(Request{Prompt: "a five-second film at 4k in a square room"}.BillingSpec(), Dimensions{700, 547})
	if meter != "ark.seedance25.480_720.text" || qty != 108000 {
		t.Fatal("ambiguous source did not use approved fallback", meter, qty)
	}
}
