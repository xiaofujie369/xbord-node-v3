package singbox

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/dns"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/service"

	mDNS "github.com/miekg/dns"
)

// DNSTypeFailover is a DNS server type that asks its upstream servers in order
// and moves to the next one when the current one times out, errors, or answers
// SERVFAIL/REFUSED. sing-box itself sends every query to exactly one server,
// so a broken resolver (or a resolver that cannot reach some authoritative
// servers) turns straight into failed lookups for users.
//
//	{"type": "failover", "tag": "dns", "servers": ["primary", "backup", "public"], "timeout": "2s"}
const DNSTypeFailover = "failover"

const defaultFailoverTimeout = 2 * time.Second

// An upstream that times out or refuses this many queries in a row is
// benched: for failoverBenchFor it is asked only after every other upstream,
// so a dead resolver costs one timeout per bench period instead of one per
// query. SERVFAIL does not count: the server is up, the name is broken.
const (
	failoverBenchAfter = 2
	failoverBenchFor   = 30 * time.Second
)

type upstreamHealth struct {
	fails        int
	benchedUntil time.Time
}

type FailoverDNSServerOptions struct {
	Servers []string           `json:"servers"`
	Timeout badoption.Duration `json:"timeout,omitempty"`
}

type failoverTransport struct {
	dns.TransportAdapter
	ctx     context.Context
	logger  log.ContextLogger
	servers []string
	timeout time.Duration
	manager adapter.DNSTransportManager
	chain   []adapter.DNSTransport

	mu     sync.Mutex
	health []upstreamHealth // by chain index
	now    func() time.Time // for tests
}

func newFailoverTransport(ctx context.Context, logger log.ContextLogger, tag string, options FailoverDNSServerOptions) (adapter.DNSTransport, error) {
	if len(options.Servers) == 0 {
		return nil, errors.New("failover dns: servers is empty")
	}
	timeout := time.Duration(options.Timeout)
	if timeout <= 0 {
		timeout = defaultFailoverTimeout
	}
	return &failoverTransport{
		TransportAdapter: dns.NewTransportAdapter(DNSTypeFailover, tag, options.Servers),
		ctx:              ctx,
		logger:           logger,
		servers:          options.Servers,
		timeout:          timeout,
	}, nil
}

func (t *failoverTransport) Start(stage adapter.StartStage) error {
	if stage != adapter.StartStateStart {
		return nil
	}
	t.manager = service.FromContext[adapter.DNSTransportManager](t.ctx)
	if t.manager == nil {
		return errors.New("failover dns: missing transport manager")
	}
	chain := make([]adapter.DNSTransport, 0, len(t.servers))
	for _, tag := range t.servers {
		if tag == t.Tag() {
			return fmt.Errorf("failover dns: %s lists itself", tag)
		}
		upstream, ok := t.manager.Transport(tag)
		if !ok {
			return fmt.Errorf("failover dns: unknown server %s", tag)
		}
		chain = append(chain, upstream)
	}
	t.chain = chain
	return nil
}

func (t *failoverTransport) Close() error { return nil }

func (t *failoverTransport) Reset() {
	for _, upstream := range t.chain {
		upstream.Reset()
	}
}

// retryable reports whether another upstream may give a better answer.
// NXDOMAIN and NOERROR are real answers and are returned as-is.
func retryable(resp *mDNS.Msg) bool {
	return resp == nil || resp.Rcode == mDNS.RcodeServerFailure || resp.Rcode == mDNS.RcodeRefused
}

func (t *failoverTransport) Exchange(ctx context.Context, message *mDNS.Msg) (*mDNS.Msg, error) {
	var (
		lastResp *mDNS.Msg
		lastErr  error
	)
	order := t.order()
	for n, i := range order {
		upstream := t.chain[i]
		if ctx.Err() != nil {
			break
		}
		qctx, cancel := context.WithTimeout(ctx, t.timeout)
		resp, err := upstream.Exchange(qctx, message.Copy())
		cancel()
		if ctx.Err() == nil { // the caller giving up says nothing about the upstream
			t.record(i, err != nil || (resp != nil && resp.Rcode == mDNS.RcodeRefused))
		}
		if err == nil && !retryable(resp) {
			if i > 0 {
				t.logger.DebugContext(ctx, "failover dns: answered by ", upstream.Tag())
			}
			return resp, nil
		}
		if err != nil {
			lastErr = err
		} else {
			lastResp = resp
		}
		if n+1 < len(order) {
			t.logger.DebugContext(ctx, "failover dns: ", upstream.Tag(), " failed, trying ", t.chain[order[n+1]].Tag())
		}
	}
	if lastResp != nil {
		return lastResp, nil
	}
	if lastErr == nil {
		lastErr = ctx.Err()
	}
	return nil, lastErr
}

func (t *failoverTransport) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// order lists chain indexes to try: healthy upstreams in configured order,
// then benched ones (still tried, so a query never fails just for being benched).
func (t *failoverTransport) order() []int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.health) != len(t.chain) {
		t.health = make([]upstreamHealth, len(t.chain))
	}
	now := t.clock()
	out := make([]int, 0, len(t.chain))
	var benched []int
	for i := range t.chain {
		if now.Before(t.health[i].benchedUntil) {
			benched = append(benched, i)
		} else {
			out = append(out, i)
		}
	}
	return append(out, benched...)
}

// record updates an upstream's health after one exchange.
func (t *failoverTransport) record(i int, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := &t.health[i]
	if !failed {
		if h.fails >= failoverBenchAfter {
			t.logger.Info("failover dns: ", t.chain[i].Tag(), " is answering again")
		}
		*h = upstreamHealth{}
		return
	}
	h.fails++
	if h.fails >= failoverBenchAfter {
		if h.fails == failoverBenchAfter {
			t.logger.Warn("failover dns: ", t.chain[i].Tag(), " failed ", h.fails, " times in a row, asking it last for ", failoverBenchFor)
		}
		h.benchedUntil = t.clock().Add(failoverBenchFor)
	}
}

// dnsTransportRegistry is sing-box's default registry plus the failover type.
func dnsTransportRegistry() *dns.TransportRegistry {
	registry := include.DNSTransportRegistry()
	dns.RegisterTransport[FailoverDNSServerOptions](registry, DNSTypeFailover, newFailoverTransport)
	return registry
}

// kernelContext replaces include.Context so custom DNS types can be parsed.
func kernelContext(ctx context.Context) context.Context {
	return box.Context(ctx, include.InboundRegistry(), include.OutboundRegistry(), include.EndpointRegistry(), dnsTransportRegistry(), include.ServiceRegistry())
}
