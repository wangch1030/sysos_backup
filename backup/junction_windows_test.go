//go:build windows

package backup

import (
	"fmt"
	"os/exec"
)

// makeJunction 创建目录联接 link → target（不需要特权）。
func makeJunction(link, target string) error {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink: %v: %s", err, out)
	}
	return nil
}
