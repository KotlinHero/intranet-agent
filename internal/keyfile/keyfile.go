// Package keyfile 读写 agent 的 OpenSSH 私钥，并在进程内推导公钥。
//
// 之前这件事靠 Git Bash 的 ssh-keygen -y；服务以 SYSTEM 运行，PATH 里不一定有
// Git，而且 keygen 只写私钥不写 .pub，导致登记时每次都要起外部进程。现在统一
// 用 x/crypto/ssh 解析，单 exe 零外部依赖。
package keyfile

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/crypto/ssh"
)

// DerivePublic 读取私钥并返回一行 OpenSSH 公钥（不含换行）。
func DerivePublic(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	signer, err := ssh.ParsePrivateKey(b)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return "", fmt.Errorf("私钥 %s 有口令，agent 不支持交互式口令", path)
		}
		return "", fmt.Errorf("解析私钥 %s 失败: %w", path, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), nil
}

// WritePublic 把公钥写到 <path>.pub（方便人工查看；失败不影响私钥）。
func WritePublic(path string) error {
	pub, err := DerivePublic(path)
	if err != nil {
		return err
	}
	return os.WriteFile(path+".pub", []byte(pub+"\n"), 0o644)
}
