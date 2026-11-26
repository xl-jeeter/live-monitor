package platform

import (
	"fmt"
	"strconv"
	"strings"
)

// firstNonEmpty 返回第一个非空（去空格后）字符串
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// parseInt64Safe 宽松地把字符串转成 int64（带千分位逗号或 "1.2万" 都能处理）
func parseInt64Safe(s string) int64 {
	s = strings.TrimSpace(strings.ReplaceAll(s, ",", ""))
	if s == "" {
		return 0
	}
	// 处理 "1.2万" / "1.2亿"
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "万"):
		mult = 10000
		s = strings.TrimSuffix(s, "万")
	case strings.HasSuffix(s, "亿"):
		mult = 100000000
		s = strings.TrimSuffix(s, "亿")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(f * float64(mult))
}

// humanCount 把整数人气格式化成 "1.5万" 之类的短字符串
func humanCount(n int64) string {
	if n <= 0 {
		return ""
	}
	return humanCountInt(n)
}

// humanCountStr 接受平台返回的字符串型人气值
func humanCountStr(s string) string {
	n := parseInt64Safe(s)
	if n <= 0 {
		return ""
	}
	return humanCountInt(n)
}

func humanCountInt(n int64) string {
	switch {
	case n >= 100000000:
		return fmt.Sprintf("%.1f亿", float64(n)/100000000)
	case n >= 10000:
		return fmt.Sprintf("%.1f万", float64(n)/10000)
	default:
		return strconv.FormatInt(n, 10)
	}
}
