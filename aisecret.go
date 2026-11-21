package main

// 后台 AI 设置的静态加密：管理员在后台填的 AI Key 先用主密钥 AES-256-GCM 加密再入库，
// 明文只出现在「保存时」和「请求 AI 前解密的瞬间」，不落盘、不出进程。
// 主密钥启动时随机生成并持久化到 data/.ai_master_key（0600）——必须落盘，否则重启后
// 库里的密文就解不开了；进程退出时内存中的主密钥主动清零。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

const aiMasterKeyFile = ".ai_master_key"

// loadOrCreateAIMasterKey 读取（或首次生成）AI 设置加密用的 32 字节主密钥。
// 生成失败时返回 nil：AI 其余配置仍可用，但保存/解密 Key 会明确报错。
func loadOrCreateAIMasterKey(dataDir string) []byte {
	p := filepath.Join(dataDir, aiMasterKeyFile)
	if b, err := os.ReadFile(p); err == nil {
		if k, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(k) == 32 {
			return k
		}
		log.Printf("警告：%s 内容无效（应为 64 位 hex），将重新生成；已保存的 AI Key 需在后台重新填写", p)
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		log.Printf("警告：生成 AI 加密主密钥失败（%v），后台保存 AI Key 不可用", err)
		return nil
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		log.Printf("警告：无法创建数据目录 %s（%v），后台保存 AI Key 不可用", dataDir, err)
		return nil
	}
	if err := os.WriteFile(p, []byte(hex.EncodeToString(k)+"\n"), 0o600); err != nil {
		log.Printf("警告：无法保存 AI 加密主密钥到 %s（%v），后台保存 AI Key 不可用", p, err)
		return nil
	}
	log.Printf("已生成 AI 设置加密主密钥并保存到 %s（多实例部署请给各节点放同一份）", p)
	return k
}

// aiSeal AES-256-GCM 加密，输出 base64(nonce+密文)；空串原样返回（表示未设置 Key）
func aiSeal(key []byte, plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if len(key) != 32 {
		return "", errors.New("AI 加密主密钥不可用")
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(append(nonce, gcm.Seal(nil, nonce, []byte(plaintext), nil)...)), nil
}

// aiOpen 解密 aiSeal 的输出
func aiOpen(key []byte, blob string) (string, error) {
	if blob == "" {
		return "", nil
	}
	if len(key) != 32 {
		return "", errors.New("AI 加密主密钥不可用")
	}
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return "", errors.New("AI Key 密文格式错误")
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("AI Key 密文不完整")
	}
	pt, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", fmt.Errorf("AI Key 解密失败（%s 与加密时不一致？请管理员在后台重新保存一次 Key）", aiMasterKeyFile)
	}
	return string(pt), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// zeroBytes 退出时清零内存中的密钥材料（与其等 OS 回收，不如主动抹掉）
func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
