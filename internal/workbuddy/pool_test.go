package workbuddy

import (
	"path/filepath"
	"testing"
	"time"
)

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m := NewManager(filepath.Join(t.TempDir(), "workbuddy.json"), nil)
	// 预置一个“新鲜但未知”的积分缓存，避免 Pick 在测试里访问真实 billing 接口。
	m.mu.Lock()
	m.creditsCache[RegionCN] = creditsCacheEntry{at: time.Now(), result: CreditsResult{Region: RegionCN}}
	m.creditsCache[RegionGlobal] = creditsCacheEntry{at: time.Now(), result: CreditsResult{Region: RegionGlobal}}
	m.mu.Unlock()
	return m
}

func addTestAccount(t *testing.T, m *Manager, id, region string) {
	t.Helper()
	_, err := m.Upsert(Account{
		ID: id, Label: id, Region: region, Domain: defaultDomain(region),
		UserID: id, AccessToken: "access-" + id, RefreshToken: "refresh-" + id,
		ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
}

// setTestCredits 直接写积分缓存（Upsert 会清缓存，必须在加账号之后调用）。
func setTestCredits(t *testing.T, m *Manager, region string, values map[string]*float64, unlimited map[string]bool) {
	t.Helper()
	res := CreditsResult{Region: region}
	for id, v := range values {
		res.Accounts = append(res.Accounts, CreditAccount{ID: id, Region: region, Credits: v, Unlimited: unlimited[id]})
	}
	for id, on := range unlimited {
		if !on {
			continue
		}
		if _, ok := values[id]; ok {
			continue
		}
		res.Accounts = append(res.Accounts, CreditAccount{ID: id, Region: region, Unlimited: true})
	}
	m.mu.Lock()
	m.creditsCache[region] = creditsCacheEntry{at: time.Now(), result: res}
	m.mu.Unlock()
}

func f(v float64) *float64 { return &v }

func TestPoolStickyHighestCreditThenSwitch(t *testing.T) {
	m := newTestManager(t)
	addTestAccount(t, m, "user:a", RegionCN)
	addTestAccount(t, m, "user:b", RegionCN)
	addTestAccount(t, m, "user:c", RegionCN)
	setTestCredits(t, m, RegionCN, map[string]*float64{"user:a": f(300), "user:b": f(200), "user:c": f(100)}, nil)

	for i := 0; i < 5; i++ {
		if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
			t.Fatalf("pick %d = %+v, want sticky user:a", i, a)
		}
	}

	m.MarkFailed(RegionCN, "user:a")
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
		t.Fatalf("after failure pick = %+v, want user:b", a)
	}
	// 粘滞在新账号上。
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
		t.Fatalf("sticky pick = %+v, want user:b", a)
	}

	m.Report("user:b", "exhausted", "credits", int64(time.Hour/time.Millisecond))
	m.MarkFailed(RegionCN, "user:b")
	// a 只是上一次报错被切换走，仍是可用且积分最高，会重新被优先选中。
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
		t.Fatalf("after b exhausted pick = %+v, want user:a", a)
	}
	m.Report("user:a", "exhausted", "credits", int64(time.Hour/time.Millisecond))
	m.MarkFailed(RegionCN, "user:a")
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:c" {
		t.Fatalf("after a exhausted pick = %+v, want user:c", a)
	}
}

func TestPoolRankingUnlimitedAndUnknown(t *testing.T) {
	m := newTestManager(t)
	addTestAccount(t, m, "user:a", RegionCN) // 积分未知
	addTestAccount(t, m, "user:b", RegionCN) // 5
	addTestAccount(t, m, "user:c", RegionCN) // 企业无限
	setTestCredits(t, m, RegionCN,
		map[string]*float64{"user:b": f(5)},
		map[string]bool{"user:c": true})

	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:c" {
		t.Fatalf("unlimited account not first: %+v", a)
	}
	m.Report("user:c", "invalid", "bad", 0)
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
		t.Fatalf("known-credit account not before unknown: %+v", a)
	}
	m.Report("user:b", "invalid", "bad", 0)
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
		t.Fatalf("unknown-credit account not last: %+v", a)
	}
}

func TestPoolExcludeCurrentReRanks(t *testing.T) {
	m := newTestManager(t)
	addTestAccount(t, m, "user:a", RegionCN)
	addTestAccount(t, m, "user:b", RegionCN)
	setTestCredits(t, m, RegionCN, map[string]*float64{"user:a": f(10), "user:b": f(20)}, nil)

	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
		t.Fatalf("pick = %+v, want user:b", a)
	}
	// 同一次请求内已试过当前账号时，切到次高分账号并成为新的当前账号。
	if a := m.Pick(RegionCN, map[string]bool{"user:b": true}); a == nil || a.ID != "user:a" {
		t.Fatalf("excluded pick = %+v, want user:a", a)
	}
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
		t.Fatalf("sticky pick = %+v, want user:a", a)
	}
}

func TestPoolSkipInvalidAndCooldown(t *testing.T) {
	m := newTestManager(t)
	addTestAccount(t, m, "user:a", RegionCN)
	addTestAccount(t, m, "user:b", RegionCN)
	setTestCredits(t, m, RegionCN, map[string]*float64{"user:a": f(99), "user:b": f(1)}, nil)

	m.Report("user:a", "invalid", "bad", 0)
	for i := 0; i < 3; i++ {
		if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
			t.Fatalf("invalid account picked: %+v", a)
		}
	}
	m.Reset("user:a")
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
		t.Fatalf("reset account not picked: %+v", a)
	}

	// 冷却中不可选；冷却到期后可重新参与（按积分仍最高）。
	m.Report("user:a", "exhausted", "credits", int64(time.Hour/time.Millisecond))
	m.MarkFailed(RegionCN, "user:a")
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:b" {
		t.Fatalf("cooling account picked: %+v", a)
	}
	m.Report("user:a", "exhausted", "credits", 1)
	time.Sleep(5 * time.Millisecond)
	if a := m.Pick(RegionCN, nil); a == nil {
		t.Fatal("expired cooldown not eligible")
	}
}

func TestPoolRegionIsolation(t *testing.T) {
	m := newTestManager(t)
	addTestAccount(t, m, "user:a", RegionCN)
	addTestAccount(t, m, "user:g", RegionGlobal)
	if a := m.Pick(RegionCN, nil); a == nil || a.ID != "user:a" {
		t.Fatalf("cn pick = %+v", a)
	}
	if a := m.Pick(RegionGlobal, nil); a == nil || a.ID != "user:g" {
		t.Fatalf("global pick = %+v", a)
	}
}

func TestStorePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "workbuddy.json")
	m := NewManager(path, nil)
	addTestAccount(t, m, "user:a", RegionCN)
	addTestAccount(t, m, "user:b", RegionCN)
	m.mu.Lock()
	m.creditsCache[RegionCN] = creditsCacheEntry{at: time.Now(), result: CreditsResult{Region: RegionCN}}
	m.mu.Unlock()
	m.pickRanked(RegionCN, nil)
	if got := m.store.Current[RegionCN]; got == "" {
		t.Fatal("current not set")
	}
	want := m.store.Current[RegionCN]
	m2 := NewManager(path, nil)
	if len(m2.Snapshot()) != 2 {
		t.Fatalf("persisted accounts = %d", len(m2.Snapshot()))
	}
	if got := m2.store.Current[RegionCN]; got != want {
		t.Fatalf("persisted current = %q, want %q", got, want)
	}
}
