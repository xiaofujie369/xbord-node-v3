package singbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/log"

	mDNS "github.com/miekg/dns"
)

type fakeTransport struct {
	dns.TransportAdapter
	rcode int
	err   error
	delay time.Duration
	calls int
}

func newFake(tag string, rcode int, err error, delay time.Duration) *fakeTransport {
	return &fakeTransport{TransportAdapter: dns.NewTransportAdapter("fake", tag, nil), rcode: rcode, err: err, delay: delay}
}

func (f *fakeTransport) Start(adapter.StartStage) error { return nil }
func (f *fakeTransport) Close() error                   { return nil }
func (f *fakeTransport) Reset()                         {}
func (f *fakeTransport) Exchange(ctx context.Context, m *mDNS.Msg) (*mDNS.Msg, error) {
	f.calls++
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	r := new(mDNS.Msg)
	r.SetRcode(m, f.rcode)
	return r, nil
}

func failoverOf(timeout time.Duration, chain ...adapter.DNSTransport) *failoverTransport {
	return &failoverTransport{
		TransportAdapter: dns.NewTransportAdapter(DNSTypeFailover, "fo", nil),
		logger:           log.NewNOPFactory().Logger(),
		timeout:          timeout,
		chain:            chain,
	}
}

func query() *mDNS.Msg {
	m := new(mDNS.Msg)
	m.SetQuestion("www.qq.com.", mDNS.TypeA)
	return m
}

func TestFailoverMovesOnServfailErrorAndTimeout(t *testing.T) {
	servfail := newFake("a", mDNS.RcodeServerFailure, nil, 0)
	broken := newFake("b", 0, errors.New("refused"), 0)
	slow := newFake("c", mDNS.RcodeSuccess, nil, time.Second)
	good := newFake("d", mDNS.RcodeSuccess, nil, 0)
	fo := failoverOf(50*time.Millisecond, servfail, broken, slow, good)

	resp, err := fo.Exchange(context.Background(), query())
	if err != nil || resp.Rcode != mDNS.RcodeSuccess {
		t.Fatalf("want NOERROR from last upstream, got %v %v", resp, err)
	}
	if servfail.calls != 1 || broken.calls != 1 || slow.calls != 1 || good.calls != 1 {
		t.Fatalf("each upstream should be tried once: %d %d %d %d", servfail.calls, broken.calls, slow.calls, good.calls)
	}
}

func TestFailoverKeepsRealAnswers(t *testing.T) {
	nx := newFake("a", mDNS.RcodeNameError, nil, 0)
	next := newFake("b", mDNS.RcodeSuccess, nil, 0)
	resp, err := failoverOf(time.Second, nx, next).Exchange(context.Background(), query())
	if err != nil || resp.Rcode != mDNS.RcodeNameError || next.calls != 0 {
		t.Fatalf("NXDOMAIN is final: %v %v calls=%d", resp, err, next.calls)
	}
}

func TestFailoverAllFailReturnsLastServfail(t *testing.T) {
	a := newFake("a", 0, errors.New("down"), 0)
	b := newFake("b", mDNS.RcodeServerFailure, nil, 0)
	resp, err := failoverOf(time.Second, a, b).Exchange(context.Background(), query())
	if err != nil || resp == nil || resp.Rcode != mDNS.RcodeServerFailure {
		t.Fatalf("want SERVFAIL response, got %v %v", resp, err)
	}
	c := newFake("c", 0, errors.New("down"), 0)
	if _, err := failoverOf(time.Second, c).Exchange(context.Background(), query()); err == nil {
		t.Fatal("want error when nothing answered")
	}
}

// The failover type must parse through sing-box's option decoding.
func TestFailoverConfigParses(t *testing.T) {
	data := []byte(`{"dns":{"servers":[
	 {"type":"udp","tag":"p","server":"127.0.0.1","server_port":5300},
	 {"type":"udp","tag":"pub","server":"1.1.1.1"},
	 {"type":"failover","tag":"fo","servers":["p","pub"],"timeout":"1500ms"}],
	 "final":"fo"}}`)
	b, _, cancel, err := prepareRuntime(data)
	if err != nil {
		t.Fatalf("parse/create: %v", err)
	}
	defer cancel()
	_ = b.Close()
}

// A dead primary is asked last after two failures, so later queries do not
// wait for its timeout; it gets the first query again once the bench expires.
func TestFailoverBenchesDeadUpstream(t *testing.T) {
	dead := newFake("dead", 0, nil, time.Second)
	good := newFake("good", mDNS.RcodeSuccess, nil, 0)
	fo := failoverOf(20*time.Millisecond, dead, good)
	clock := time.Unix(1000, 0)
	fo.now = func() time.Time { return clock }

	for i := 0; i < 2; i++ {
		if resp, err := fo.Exchange(context.Background(), query()); err != nil || resp.Rcode != mDNS.RcodeSuccess {
			t.Fatalf("query %d: %v %v", i, resp, err)
		}
	}
	if dead.calls != 2 {
		t.Fatalf("dead should be tried first twice, calls=%d", dead.calls)
	}
	for i := 0; i < 5; i++ {
		start := time.Now()
		_, _ = fo.Exchange(context.Background(), query())
		if d := time.Since(start); d > 15*time.Millisecond {
			t.Fatalf("benched upstream still delays queries: %v", d)
		}
	}
	if dead.calls != 2 || good.calls != 7 {
		t.Fatalf("while benched only good is asked: dead=%d good=%d", dead.calls, good.calls)
	}

	clock = clock.Add(failoverBenchFor + time.Second)
	dead.delay = 0
	dead.rcode = mDNS.RcodeSuccess
	_, _ = fo.Exchange(context.Background(), query())
	if dead.calls != 3 || good.calls != 7 {
		t.Fatalf("after the bench the primary is first again: dead=%d good=%d", dead.calls, good.calls)
	}
}

// When every other upstream fails, a benched one is still asked.
func TestFailoverStillAsksBenchedLast(t *testing.T) {
	a := newFake("a", 0, errors.New("down"), 0)
	b := newFake("b", 0, errors.New("down"), 0)
	fo := failoverOf(time.Second, a, b)
	_, _ = fo.Exchange(context.Background(), query())
	_, _ = fo.Exchange(context.Background(), query()) // a and b now benched
	a.err = nil
	a.rcode = mDNS.RcodeSuccess
	resp, err := fo.Exchange(context.Background(), query())
	if err != nil || resp.Rcode != mDNS.RcodeSuccess || a.calls != 3 {
		t.Fatalf("benched upstream must still answer: %v %v calls=%d", resp, err, a.calls)
	}
}

// SERVFAIL means the server is up: it is never benched for it.
func TestFailoverServfailDoesNotBench(t *testing.T) {
	sf := newFake("sf", mDNS.RcodeServerFailure, nil, 0)
	good := newFake("good", mDNS.RcodeSuccess, nil, 0)
	fo := failoverOf(time.Second, sf, good)
	for i := 0; i < 5; i++ {
		_, _ = fo.Exchange(context.Background(), query())
	}
	if sf.calls != 5 {
		t.Fatalf("SERVFAIL upstream should stay first: calls=%d", sf.calls)
	}
}
