package backup

import "strings"

// windowsReservedNames 是 Windows 上不能用作文件名的设备名（不区分大小写，不看扩展名）。
var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	// 带上标数字的变体（COM¹、LPT² 等）同样被保留
	"COM¹": true, "COM²": true, "COM³": true,
	"LPT¹": true, "LPT²": true, "LPT³": true,
}

// windowsSafeComponent 判断路径分量能否安全地作为 Windows 文件名。
//
// 这些名字在 Win32 下会被系统重新解释，轻则写到别处，重则借 ".." 越界：
//   - 反斜杠：被当作路径分隔符（"a\\..\\..\\x" 清理后会逃出目标目录）
//   - 冒号：盘符或备用数据流
//   - < > " | ? * 与控制字符：Win32 非法字符
//   - 保留设备名（CON、NUL、COM1…）
//   - 以句点或空格结尾：会被系统静默剥离
func windowsSafeComponent(name string) bool {
	if name == "" {
		return false
	}
	if strings.ContainsAny(name, `\/:*?"<>|`) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 {
			return false
		}
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") {
		return false
	}
	stem := strings.ToUpper(name)
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	return !windowsReservedNames[stem]
}
