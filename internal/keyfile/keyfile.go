// Package keyfile 读写 agent 的 OpenSSH 私钥，并在进程内推导公钥。
//
// 之前这件事靠 Git Bash 的 ssh-keygen -y；服务以 SYSTEM 运行，PATH 里不一定有
// Git，而且 keygen 只写私钥不写 .pub，导致登记时每次都要起外部进程。现在统一
// 用 x/crypto/ssh 解析，单 exe 零外部依赖。
package keyfile

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
)

// Generate 生成一把 ed25519 私钥（OpenSSH 格式）并写入 path，同时写 path.pub。
// 返回一行 OpenSSH 公钥（不含换行）。目标文件已存在则报错，不静默覆盖。
func Generate(path string) (string, error) {
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("%s 已存在，先备份再删除", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}

	// OpenSSH 私钥格式：Win7 上 Git Bash 的 ssh.exe 能直接读（external 回退模式）。
	block, err := ssh.MarshalPrivateKey(priv, "intranet-agent")
	if err != nil {
		return "", fmt.Errorf("序列化私钥失败: %w", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		return "", err
	}

	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", err
	}
	authorized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	// .pub 只是方便人工查看，写失败不影响私钥可用。
	_ = os.WriteFile(path+".pub", []byte(authorized+"\n"), 0o644)
	return authorized, nil
}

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
