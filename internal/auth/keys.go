// Package auth 提供 API Key 鉴权。
//
// 三条实现要点，都是「看起来能用、实际有洞」的地方：
//
//  1. 比较必须常量时间。用 `==` 逐字节比较，攻击者能靠响应时间差一个字符一个字符
//     猜出密钥（时序攻击）。这里先各自 sha256 再 ConstantTimeCompare，
//     顺带让「密钥长度」也不再泄漏。
//  2. 不提前 return。命中即返回会让「第几个 key 匹配」通过耗时暴露出来，
//     所以遍历全部候选、只累积结果。
//  3. 日志与限流桶里只用名字或摘要前缀，绝不出现明文密钥——日志是最容易泄漏的地方。
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

// Key 是一个调用方凭据。
//
// 注意这里没有 Secret 字段：解析完就把明文丢掉，只留摘要。
// 这样即使 Key 被打印到日志里，也不会泄漏凭据。
//
// 标识用 Name 而不是密钥摘要，这一点是为密钥轮换准备的：
// 摘要会随密钥变，一旦换 key，限流桶和并发配额就会重置；
// 而名字是稳定的，新旧两把密钥指向同一个调用方、同一份额度。
type Key struct {
	Name    string // 调用方标识：日志、限流桶名、并发配额都按它算
	RPM     int    // 每分钟请求上限，0 表示用全局默认
	TaskRPM int    // 提交任务的每分钟上限，0 表示用全局默认

	digest [32]byte
}

// Set 是密钥集合。
type Set struct {
	keys []Key
}

// New 构造密钥集合。
func New(keys []Key) *Set { return &Set{keys: keys} }

// Len 返回密钥数量。为 0 表示未启用鉴权。
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.keys)
}

// Names 返回去重后的调用方名字，启动日志用（不含密钥）。
func (s *Set) Names() []string {
	if s == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(s.keys))
	out := make([]string, 0, len(s.keys))
	for _, k := range s.keys {
		if _, ok := seen[k.Name]; ok {
			continue // 轮换过渡期同名会有多把密钥，日志里只列一次
		}
		seen[k.Name] = struct{}{}
		out = append(out, k.Name)
	}
	return out
}

// Callers 返回去重后的调用方数量（轮换过渡期一个调用方可能有两把密钥）。
func (s *Set) Callers() int {
	if s == nil {
		return 0
	}
	seen := make(map[string]struct{}, len(s.keys))
	for _, k := range s.keys {
		seen[k.Name] = struct{}{}
	}
	return len(seen)
}

// Lookup 查找密钥对应的调用方。
//
// 遍历全部候选而不提前返回：命中位置不同会导致耗时不同，
// 那也是可利用的信息。
func (s *Set) Lookup(secret string) (Key, bool) {
	if s == nil || len(s.keys) == 0 || secret == "" {
		return Key{}, false
	}
	sum := sha256.Sum256([]byte(secret))

	matched := 0
	var hit Key
	for _, k := range s.keys {
		if subtle.ConstantTimeCompare(sum[:], k.digest[:]) == 1 {
			matched = 1
			hit = k
		}
	}
	if matched == 0 {
		return Key{}, false
	}
	return hit, true
}

// ParseKeys 解析 API_KEYS 配置。
//
// 格式：逗号分隔的 `name:secret[:rpm[:task_rpm]]`，也接受只写 secret
// （名字自动取摘要前缀）。密钥里不能有冒号或逗号——这条写进 README。
//
// **同名多条是允许的**，这就是密钥轮换的过渡期：同一个调用方挂新旧两把密钥，
// 客户端换 key 的过程中谁都不会 401。同名条目的配额必须一致，否则
// 「同一个调用方两套限额」没法解释，只会变成事故。
func ParseKeys(raw string) ([]Key, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}

	var out []Key
	seen := make(map[string]Key)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		parts := strings.Split(item, ":")
		if len(parts) > 4 {
			return nil, fmt.Errorf("API_KEYS 条目 %q 格式错误：最多四段 name:secret[:rpm[:task_rpm]]", item)
		}

		var name, secret string
		var rpm, taskRPM int
		switch len(parts) {
		case 1:
			secret = strings.TrimSpace(parts[0])
		default:
			name, secret = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
			if len(parts) >= 3 {
				n, err := parseQuota(parts[2])
				if err != nil {
					return nil, fmt.Errorf("API_KEYS 条目 %q 的 rpm 非法: %w", item, err)
				}
				rpm = n
			}
			if len(parts) == 4 {
				n, err := parseQuota(parts[3])
				if err != nil {
					return nil, fmt.Errorf("API_KEYS 条目 %q 的 task_rpm 非法: %w", item, err)
				}
				taskRPM = n
			}
		}
		if secret == "" {
			return nil, fmt.Errorf("API_KEYS 条目 %q 缺少密钥", item)
		}

		digest := sha256.Sum256([]byte(secret))
		if name == "" {
			name = "key-" + hex.EncodeToString(digest[:])[:8]
		}
		if prev, ok := seen[name]; ok && (prev.RPM != rpm || prev.TaskRPM != taskRPM) {
			return nil, fmt.Errorf(
				"API_KEYS 里名字 %q 出现多次但配额不一致（同名多把密钥只用于轮换过渡，配额必须相同）", name)
		}

		k := Key{Name: name, RPM: rpm, TaskRPM: taskRPM, digest: digest}
		seen[name] = k
		out = append(out, k)
	}
	return out, nil
}

// parseQuota 解析配额：空串表示「用全局默认」，其余必须是正整数。
func parseQuota(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	if n < 0 {
		return 0, fmt.Errorf("配额不能为负数: %d", n)
	}
	return n, nil
}
