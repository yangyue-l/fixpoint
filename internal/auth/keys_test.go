package auth

import (
	"strings"
	"testing"
)

// TestParseKeysFormats 覆盖四种写法与各种错误输入。
func TestParseKeysFormats(t *testing.T) {
	keys, err := ParseKeys("svc-a:s3cr3t-a:600:30, s3cr3t-b ,ci:tok-c:120")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if len(keys) != 3 {
		t.Fatalf("应该有 3 个密钥，实际 %d 个", len(keys))
	}

	a := keys[0]
	if a.Name != "svc-a" || a.RPM != 600 || a.TaskRPM != 30 {
		t.Fatalf("第一段解析不对: %+v", a)
	}
	// 只写 secret 时名字自动取摘要前缀
	if !strings.HasPrefix(keys[1].Name, "key-") {
		t.Fatalf("裸密钥应该自动命名，实际 %q", keys[1].Name)
	}
	if keys[2].RPM != 120 || keys[2].TaskRPM != 0 {
		t.Fatalf("第三段解析不对: %+v", keys[2])
	}
}

// TestParseKeysRejectsBadInput 确认配置写错时启动就失败，而不是带着半吊子配置跑起来。
func TestParseKeysRejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"同名但配额不一致": "a:k1:100,a:k2:200",
		"段数过多":     "a:k1:10:20:30",
		"缺少密钥":     "a:",
		"rpm 非法":   "a:k1:abc",
		"rpm 为负":   "a:k1:-5",
	}
	for name, raw := range cases {
		if _, err := ParseKeys(raw); err == nil {
			t.Fatalf("%s 应该报错，实际通过了", name)
		}
	}
}

// TestParseKeysEmpty 确认空配置不是错误（表示不启用鉴权）。
func TestParseKeysEmpty(t *testing.T) {
	keys, err := ParseKeys("   ")
	if err != nil {
		t.Fatalf("空配置不该报错: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("空配置应该解析出 0 个密钥，实际 %d 个", len(keys))
	}
}

// TestLookup 覆盖命中与未命中。
func TestLookup(t *testing.T) {
	keys, err := ParseKeys("svc-a:secret-a,svc-b:secret-b")
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	set := New(keys)

	got, ok := set.Lookup("secret-b")
	if !ok || got.Name != "svc-b" {
		t.Fatalf("应该命中 svc-b，实际 ok=%v key=%+v", ok, got)
	}

	for _, bad := range []string{"", "secret", "secret-c", "secret-b "} {
		if _, ok := set.Lookup(bad); ok {
			t.Fatalf("密钥 %q 不该命中", bad)
		}
	}
}

// TestLookupNilAndEmpty 确认空集合不会 panic。
func TestLookupNilAndEmpty(t *testing.T) {
	var nilSet *Set
	if _, ok := nilSet.Lookup("x"); ok {
		t.Fatal("nil 集合不该命中")
	}
	if nilSet.Len() != 0 {
		t.Fatal("nil 集合长度应为 0")
	}

	empty := New(nil)
	if _, ok := empty.Lookup("x"); ok {
		t.Fatal("空集合不该命中")
	}
}

// TestNames 确认启动日志只打印名字，不含密钥。
func TestNames(t *testing.T) {
	keys, _ := ParseKeys("svc-a:secret-a,svc-b:secret-b")
	names := New(keys).Names()
	if len(names) != 2 || names[0] != "svc-a" || names[1] != "svc-b" {
		t.Fatalf("名字列表不对: %v", names)
	}
	for _, n := range names {
		if strings.Contains(n, "secret") {
			t.Fatalf("名字里出现了密钥明文: %q", n)
		}
	}
}

// TestKeyRotation 覆盖密钥轮换的过渡期：同一个调用方挂新旧两把密钥，
// 两把都能通过鉴权，而且算作同一个调用方。
//
// 这是「换 key 必须让所有客户端同时改」这个死结的唯一解法：
// 先同时接受新旧，客户端慢慢切，切完再撤掉旧的。
func TestKeyRotation(t *testing.T) {
	set := New(mustKeys(t, "demo:new-secret:600:10,demo:old-secret:600:10"))

	for _, secret := range []string{"new-secret", "old-secret"} {
		k, ok := set.Lookup(secret)
		if !ok {
			t.Fatalf("过渡期两把密钥都该通过: %s", secret)
		}
		if k.Name != "demo" {
			t.Fatalf("两把密钥应指向同一个调用方，实际 %q", k.Name)
		}
	}

	// 调用方只有一个，密钥有两把：日志里不能把 demo 列两遍，
	// 否则「到底有几个调用方」会被读错。
	if got := set.Callers(); got != 1 {
		t.Fatalf("调用方应为 1 个，实际 %d", got)
	}
	if got := set.Len(); got != 2 {
		t.Fatalf("密钥应有 2 把，实际 %d", got)
	}
	if names := set.Names(); len(names) != 1 || names[0] != "demo" {
		t.Fatalf("名字列表应去重，实际 %v", names)
	}

	// 撤掉旧密钥后，旧的就该失效——这是轮换的最后一步
	after := New(mustKeys(t, "demo:new-secret:600:10"))
	if _, ok := after.Lookup("old-secret"); ok {
		t.Fatal("旧密钥撤掉后不该再通过")
	}
}

func mustKeys(t *testing.T, raw string) []Key {
	t.Helper()
	keys, err := ParseKeys(raw)
	if err != nil {
		t.Fatalf("解析 %q 失败: %v", raw, err)
	}
	return keys
}
