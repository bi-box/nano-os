package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nano/internal/vault"
)

// Master password is read ONLY from NANO_VAULT_PASS or stdin (never argv, so `ps` cannot see it).
func vaultReadPass(prompt string, stdin *bufio.Reader) string {
	if v := os.Getenv("NANO_VAULT_PASS"); v != "" {
		return v
	}
	fmt.Fprint(os.Stderr, prompt)
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		fatal("请通过环境变量 NANO_VAULT_PASS 或标准输入第一行提供主密码（不要用命令行参数传主密码）")
	}
	return strings.TrimRight(line, "\r\n")
}

func vaultOpenUnlocked(dataDir string, stdin *bufio.Reader) *vault.Store {
	st, err := vault.Unlock(dataDir, vaultReadPass("主密码: ", stdin))
	if err != nil {
		fatal("解锁保险库失败: %v", err)
	}
	return st
}

func vaultFind(st *vault.Store, ref string) (vault.Entry, error) {
	list, err := st.List()
	if err != nil {
		return vault.Entry{}, err
	}
	for _, e := range list {
		if e.ID == ref {
			return e, nil
		}
	}
	var matches []vault.Entry
	for _, e := range list {
		if strings.EqualFold(e.Title, ref) {
			return e, nil
		}
		if strings.Contains(strings.ToLower(e.Title), strings.ToLower(ref)) {
			matches = append(matches, e)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return vault.Entry{}, fmt.Errorf("匹配到 %d 个标题包含 %q 的条目，请用 ID 精确指定", len(matches), ref)
	}
	return vault.Entry{}, fmt.Errorf("未找到匹配 %q 的条目", ref)
}

func vaultPrintTOTP(st *vault.Store, id string) {
	if r, err := st.TOTPFor(id, time.Now()); err == nil {
		fmt.Printf("TOTP: %s（剩余 %d 秒有效）\n", r.Code, r.Remaining)
	}
}

func cmdVault(args []string) {
	if len(args) == 0 {
		fmt.Println(`用法: nano vault <子命令> [--data <目录>] [选项]
子命令:
  init                                   初始化新保险库（主密码走 NANO_VAULT_PASS 或 stdin，至少 8 位）
  status                                 查看保险库是否存在
  list [--show]                          列出条目（默认隐藏密码，显示 TOTP 口令）
  add --title T [--username U] [--password P | NANO_VAULT_ITEM_PASSWORD] [--url U] [--notes N] [--totp 密钥或otpauth链接]
  get <id或标题>                          打印条目完整密码与当前 TOTP 口令
  rm <id或标题>                           删除条目
  passwd                                 修改主密码（新密码走 NANO_VAULT_NEW_PASS 或 stdin 第二行）
  otp <base32密钥或otpauth链接>            无状态计算 TOTP 口令（无需创建保险库）
说明: 条目落盘于 <data>/vault.json（0600 AES-256-GCM 加密），绝不在磁盘保存明文或主密码。`)
		return
	}
	sub := args[0]
	rest := args[1:]

	// Stateless TOTP helper needs no data dir or master password.
	if sub == "otp" {
		if len(rest) == 0 {
			fatal("用法: nano vault otp <base32密钥或otpauth链接>")
		}
		sec, d, p, alg, err := vault.ParseTOTPSecret(strings.Join(rest, " "))
		if err != nil {
			fatal("TOTP 密钥无效: %v", err)
		}
		r, err := vault.GenerateTOTP(sec, d, p, alg, time.Now())
		if err != nil {
			fatal("计算 TOTP 失败: %v", err)
		}
		fmt.Printf("%s  (剩余 %d 秒, %d 位, %d 秒周期)\n", r.Code, r.Remaining, r.Digits, r.Period)
		return
	}

	fs := flag.NewFlagSet("vault", flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "nano 数据目录")
	show := fs.Bool("show", false, "list 时显示明文密码")
	title := fs.String("title", "", "条目标题")
	username := fs.String("username", "", "用户名")
	password := fs.String("password", "", "条目密码（推荐改用环境变量 NANO_VAULT_ITEM_PASSWORD 避免 argv 泄露）")
	itemURL := fs.String("url", "", "关联 URL")
	notes := fs.String("notes", "", "备注")
	totpSec := fs.String("totp", "", "TOTP base32 密钥或 otpauth:// 链接")
	idFlag := fs.String("id", "", "指定/更新条目 ID")

	// Allow flags either before or after positional args: reorder for `get`/`rm`.
	if (sub == "get" || sub == "rm") && len(rest) > 0 {
		// Extract leading positional if user wrote `nano vault get mytitle --data x`.
		if !strings.HasPrefix(rest[0], "-") {
			ref := rest[0]
			rest = rest[1:]
			fs.Parse(rest)
			cmdVaultByRef(sub, *dataDir, ref)
			return
		}
	}
	fs.Parse(rest)
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	stdin := bufio.NewReader(os.Stdin)

	switch sub {
	case "init":
		pass := vaultReadPass("设置主密码: ", stdin)
		st, err := vault.Init(absData, pass)
		if err != nil {
			fatal("初始化失败: %v", err)
		}
		defer st.Lock()
		fmt.Printf("已创建加密保险库: %s（0600，主密码请牢记，无法找回）\n", filepath.Join(absData, "vault.json"))
	case "status":
		fmt.Printf("保险库已初始化: %v (%s)\n", vault.Exists(absData), absData)
	case "list":
		st := vaultOpenUnlocked(absData, stdin)
		defer st.Lock()
		list, err := st.List()
		if err != nil {
			fatal("读取失败: %v", err)
		}
		if len(list) == 0 {
			fmt.Println("保险库为空（用 nano vault add --title ... 添加条目）。")
			return
		}
		for _, e := range list {
			pw := "****"
			if *show {
				pw = e.Password
			}
			fmt.Printf("%s  %-24s  用户=%s  密码=%s  标签备注=%s\n", e.ID, e.Title, e.Username, pw, e.Notes)
			vaultPrintTOTP(st, e.ID)
		}
	case "add", "set":
		st := vaultOpenUnlocked(absData, stdin)
		defer st.Lock()
		in := vault.Entry{
			ID:         *idFlag,
			Title:      *title,
			Username:   *username,
			Password:   *password,
			URL:        *itemURL,
			Notes:      *notes,
			TOTPSecret: *totpSec,
		}
		if pw := os.Getenv("NANO_VAULT_ITEM_PASSWORD"); pw != "" && *password == "" {
			in.Password = pw
		}
		if in.ID != "" {
			if old, ok := st.Get(in.ID); ok {
				setFlags := map[string]bool{}
				fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
				if !setFlags["title"] {
					in.Title = old.Title
				}
				if !setFlags["username"] {
					in.Username = old.Username
				}
				if !setFlags["password"] && os.Getenv("NANO_VAULT_ITEM_PASSWORD") == "" {
					in.Password = old.Password
				}
				if !setFlags["url"] {
					in.URL = old.URL
				}
				if !setFlags["notes"] {
					in.Notes = old.Notes
				}
				if !setFlags["totp"] {
					in.TOTPSecret = old.TOTPSecret
				}
			}
		}
		saved, err := st.Put(in)
		if err != nil {
			fatal("保存条目失败: %v", err)
		}
		fmt.Printf("已保存条目 %s (%s)\n", saved.ID, saved.Title)
		vaultPrintTOTP(st, saved.ID)
	case "get", "rm":
		if len(fs.Args()) == 0 {
			fatal("请提供条目 ID 或标题")
		}
		cmdVaultByRef(sub, absData, strings.Join(fs.Args(), " "))
	case "passwd":
		st := vaultOpenUnlocked(absData, stdin)
		defer st.Lock()
		np := os.Getenv("NANO_VAULT_NEW_PASS")
		if np == "" {
			fmt.Fprint(os.Stderr, "新主密码: ")
			line, _ := stdin.ReadString('\n')
			np = strings.TrimRight(line, "\r\n")
		}
		if err := st.ChangePassword(np); err != nil {
			fatal("修改主密码失败: %v", err)
		}
		fmt.Println("主密码已更新，保险库已用新密钥重新加密。")
	default:
		fatal("未知 vault 子命令 %q", sub)
	}
}

func cmdVaultByRef(sub, absData, ref string) {
	stdin := bufio.NewReader(os.Stdin)
	st := vaultOpenUnlocked(absData, stdin)
	defer st.Lock()
	e, err := vaultFind(st, ref)
	if err != nil {
		fatal("%v", err)
	}
	if sub == "rm" {
		ok, err := st.Delete(e.ID)
		if err != nil || !ok {
			fatal("删除失败: %v", err)
		}
		fmt.Printf("已删除条目 %s (%s)\n", e.ID, e.Title)
		return
	}
	fmt.Printf("ID: %s\n标题: %s\n用户名: %s\n密码: %s\nURL: %s\n备注: %s\n", e.ID, e.Title, e.Username, e.Password, e.URL, e.Notes)
	vaultPrintTOTP(st, e.ID)
}
