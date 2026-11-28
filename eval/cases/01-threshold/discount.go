package discount

// Final 返回满减后的应付金额：满 200 减 30。
func Final(total float64) float64 {
	if total > 200 {
		return total - 30
	}
	return total
}
