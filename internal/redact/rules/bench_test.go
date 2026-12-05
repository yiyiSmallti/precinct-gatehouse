package rules

import (
	"strconv"
	"strings"
	"testing"
)

// benchText is a realistic agent prompt: code, logs, English and Chinese
// prose, with PII on some lines (as in a support or ops conversation).
func benchText(size int) string {
	lines := []string{
		"func (s *Server) handle(w http.ResponseWriter, r *http.Request) error {",
		"\tbody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20)) // read at most 1 MiB",
		"\tif err != nil { return fmt.Errorf(\"read body: %w\", err) }",
		"2026-11-30T12:04:05.123Z INFO request id=req_8f3a2c1d status=200 latency_ms=153 bytes=20480",
		"2026-11-30T12:04:06.001Z WARN upstream 10.12.3.4:8443 slow (2310 ms), retrying attempt=2/3",
		"The deployment to build-07.corp failed with exit status 2; see the excerpt below for details.",
		"请帮我检查一下这个函数的实现，联系人张伟，手机号 13812345678，邮箱 zhang.wei@example.com。",
		"会议纪要：下周一上午十点在三楼会议室讨论季度规划，请各位提前准备材料，预算 120000 元。",
		"客户身份证号 110101199003074578，银行卡 6222020200112233445，请勿外传。",
		"export OPENAI_API_KEY=sk-proj-abcdefghijklmnopqrstuvwxyz0123456789ABCD and rerun the job.",
		"Lorem ipsum dolor sit amet, consectetur adipiscing elit, sed do eiusmod tempor incididunt ut labore.",
		"\tfor i := 0; i < len(items); i++ { if items[i].ID == id { return items[i], nil } }",
		"| 2024-01-15 | 订单号 13900001111 | 已发货 | 京A12345 | 192.168.1.20 |",
		"  File \"/usr/lib/python3.12/site-packages/requests/adapters.py\", line 519, in send",
		"Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U",
		"password = \"hunter2hunter2\"  # TODO move to the vault",
	}
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		b.WriteString(lines[i%len(lines)])
		b.WriteByte('\n')
	}
	return b.String()
}

func BenchmarkDetect(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20} {
		text := benchText(size)
		d := New(nil)
		b.Run(sizeName(size), func(b *testing.B) {
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				d.Detect(text)
			}
		})
	}
}

func sizeName(n int) string {
	if n >= 1<<20 {
		return strconv.Itoa(n>>20) + "MiB"
	}
	return strconv.Itoa(n>>10) + "KiB"
}
