// 文件名安全化。
//
// 进度、审计、确认、报告、复查 SQL 的文件名都拼了表名。表名来自配置，已受 identRe
// 约束（字母/数字/下划线），正常路径下是安全的；这里再做一层防御，避免将来有调用方
// 传入含路径分隔符或相对路径成分的名字，把文件写到输出目录之外。
package main

import (
	"fmt"
	"strings"
)

// safeFileComponent 把任意字符串转成可安全用作文件名片段的形式。
// 合法标识符原样返回，保持既有文件名格式不变；其余字符按字节转成 _XX 十六进制，
// 因此 / \ . 等路径成分不会原样进入文件名。
func safeFileComponent(s string) string {
	if s == "" {
		return "_empty"
	}
	// 先判断是否需要转义：合法标识符原样返回，保持既有文件名格式。
	plain := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			plain = false
			break
		}
	}
	if plain {
		return s
	}
	// 有非法字符时整串转义：前缀 x 避免与恰好叫 "a_2Fb" 的合法表名撞名，
	// 每个字节写成 _XX，/ \ . 等路径成分不会原样进入文件名。
	var b strings.Builder
	b.WriteString("x")
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "_%02X", c)
		}
	}
	return b.String()
}
