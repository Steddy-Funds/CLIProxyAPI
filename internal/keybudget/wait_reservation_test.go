package keybudget

import "testing"

func TestAReservationResumesAtItsOriginalCostAfterLateUsage(t *testing.T) {
	for _, tc := range []struct {
		key                      string
		left, shared, guaranteed float64
	}{
		{"swarm", 8, 2, 0},
		{"team", 18, 0, 2},
	} {
		t.Run(tc.key, func(t *testing.T) {
			b := newGateBench(gateKey("prod", "free", "claude", 30.0, 0.0), gateKey("swarm", "limited"), gateKey("team", "limited", "claude", 10.0, 0.0))
			b.ledger.recent[tc.key] = 2
			b.read(gateNoon, halfUsed("a", "claude"))
			b.setPot("claude", 20, gateNoon)
			g := b.gate
			book := g.read("claude", gateNoon)
			g.mu.Lock()
			p := g.provider("claude")
			release, resume := g.reserve(p, book, g.policy.standing(tc.key))
			g.mu.Unlock()
			check := func(pot, shared, guaranteed float64) {
				t.Helper()
				g.mu.Lock()
				defer g.mu.Unlock()
				if !near2(p.pot.USD, pot, 1e-6) || usdOf(p.reserved) != shared || usdOf(p.inside[tc.key]) != guaranteed {
					t.Fatalf("pot %.2f, shared %.2f, guaranteed %.2f, want %.2f, %.2f, %.2f", p.pot.USD, usdOf(p.reserved), usdOf(p.inside[tc.key]), pot, shared, guaranteed)
				}
			}
			check(20, tc.shared, tc.guaranteed)
			release()
			check(20, 0, 0)
			b.ledger.spend(tc.key, "claude", 12, gateNoon)
			b.ledger.recent[tc.key] = 12
			g.write("claude", gateNoon)
			check(tc.left, 0, 0)
			resume()
			check(tc.left, tc.shared, tc.guaranteed)
			release()
			g.write("claude", gateNoon)
			check(tc.left, 0, 0)
		})
	}
}
