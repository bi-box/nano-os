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
		fatal("%s", tr("请通过环境变量 NANO_VAULT_PASS 或标准输入第一行提供主密码（不要用命令行参数传主密码）", "Please provide master password via NANO_VAULT_PASS env or first line of stdin (never via argv)"))
	}
	return strings.TrimRight(line, "\r\n")
}

func vaultOpenUnlocked(dataDir string, stdin *bufio.Reader) *vault.Store {
	st, err := vault.Unlock(dataDir, vaultReadPass(tr("主密码: ", "Master password: "), stdin))
	if err != nil {
		fatal(tr("解锁保险库失败: %s", "Failed to unlock vault: %s"), trErr(err))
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
		return vault.Entry{}, fmt.Errorf(tr("匹配到 %d 个标题包含 %q 的条目，请用 ID 精确指定", "matched %d entries containing %q; specify exact ID"), len(matches), ref)
	}
	return vault.Entry{}, fmt.Errorf(tr("未找到匹配 %q 的条目", "no entry matching %q"), ref)
}

func vaultPrintTOTP(st *vault.Store, id string) {
	if r, err := st.TOTPFor(id, time.Now()); err == nil {
		fmt.Printf(tr("TOTP: %s（剩余 %d 秒有效）\n", "TOTP: %s (%ds remaining)\n"), r.Code, r.Remaining)
	}
}

func cmdVault(args []string) {
	if len(args) == 0 {
		if cliIsEN() {
			fmt.Println(`Usage: nano vault <subcommand> [--data <dir>] [flags]
Subcommands:
  init                                   Initialize a new vault (master pass via NANO_VAULT_PASS or stdin, min 8 chars)
  status                                 Check whether the vault is initialized
  list [--show]                          List entries (passwords hidden by default; shows live TOTP codes)
  add --title T [--username U] [--password P | NANO_VAULT_ITEM_PASSWORD] [--url U] [--notes N] [--totp secret|otpauth]
  get <id_or_title>                      Print full entry password and live TOTP code
  rm <id_or_title>                       Delete an entry
  passwd                                 Change master password (new pass via NANO_VAULT_NEW_PASS or stdin)
  otp <base32_or_otpauth>                Compute stateless TOTP code (no vault required)
Note: Entries are AES-256-GCM encrypted in <data>/vault.json (0600); plaintext and master password are never stored.`)
		} else {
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
		}
		return
	}
	sub := args[0]
	rest := args[1:]

	// Stateless TOTP helper needs no data dir or master password.
	if sub == "otp" {
		if len(rest) == 0 {
			fatal("%s", tr("用法: nano vault otp <base32密钥或otpauth链接>", "Usage: nano vault otp <base32_secret_or_otpauth_uri>"))
		}
		sec, d, p, alg, err := vault.ParseTOTPSecret(strings.Join(rest, " "))
		if err != nil {
			fatal(tr("TOTP 密钥无效: %s", "Invalid TOTP secret: %s"), trErr(err))
		}
		r, err := vault.GenerateTOTP(sec, d, p, alg, time.Now())
		if err != nil {
			fatal(tr("计算 TOTP 失败: %s", "TOTP generation failed: %s"), trErr(err))
		}
		fmt.Printf(tr("%s  (剩余 %d 秒, %d 位, %d 秒周期)\n", "%s  (%ds left, %d digits, %ds period)\n"), r.Code, r.Remaining, r.Digits, r.Period)
		return
	}

	fs := flag.NewFlagSet("vault", flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), tr("nano 数据目录", "nano data directory"))
	show := fs.Bool("show", false, tr("list 时显示明文密码", "show plaintext passwords in list"))
	title := fs.String("title", "", tr("条目标题", "entry title"))
	username := fs.String("username", "", tr("用户名", "username"))
	password := fs.String("password", "", tr("条目密码（推荐改用环境变量 NANO_VAULT_ITEM_PASSWORD 避免 argv 泄露）", "entry password (prefer NANO_VAULT_ITEM_PASSWORD env)"))
	itemURL := fs.String("url", "", tr("关联 URL", "associated URL"))
	notes := fs.String("notes", "", tr("备注", "notes"))
	totpSec := fs.String("totp", "", tr("TOTP base32 密钥或 otpauth:// 链接", "TOTP base32 secret or otpauth:// URI"))
	idFlag := fs.String("id", "", tr("指定/更新条目 ID", "specify/update entry ID"))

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
		pass := vaultReadPass(tr("设置主密码: ", "Set master password: "), stdin)
		st, err := vault.Init(absData, pass)
		if err != nil {
			fatal(tr("初始化失败: %s", "Init failed: %s"), trErr(err))
		}
		defer st.Lock()
		fmt.Printf(tr("已创建加密保险库: %s（0600，主密码请牢记，无法找回）\n", "Created encrypted vault: %s (0600; remember your master password — it cannot be recovered)\n"), filepath.Join(absData, "vault.json"))
	case "status":
		fmt.Printf(tr("保险库已初始化: %v (%s)\n", "Vault initialized: %v (%s)\n"), vault.Exists(absData), absData)
	case "list":
		st := vaultOpenUnlocked(absData, stdin)
		defer st.Lock()
		list, err := st.List()
		if err != nil {
			fatal(tr("读取失败: %s", "Read failed: %s"), trErr(err))
		}
		if len(list) == 0 {
			fmt.Println(tr("保险库为空（用 nano vault add --title ... 添加条目）。", "Vault is empty (run nano vault add --title ... to add an entry)."))
			return
		}
		for _, e := range list {
			pw := "****"
			if *show {
				pw = e.Password
			}
			fmt.Printf(tr("%s  %-24s  用户=%s  密码=%s  标签备注=%s\n", "%s  %-24s  user=%s  pass=%s  notes=%s\n"), e.ID, e.Title, e.Username, pw, e.Notes)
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
			fatal(tr("保存条目失败: %s", "Failed to save entry: %s"), trErr(err))
		}
		fmt.Printf(tr("已保存条目 %s (%s)\n", "Saved entry %s (%s)\n"), saved.ID, saved.Title)
		vaultPrintTOTP(st, saved.ID)
	case "get", "rm":
		if len(fs.Args()) == 0 {
			fatal("%s", tr("请提供条目 ID 或标题", "Please provide an entry ID or title"))
		}
		cmdVaultByRef(sub, absData, strings.Join(fs.Args(), " "))
	case "passwd":
		st := vaultOpenUnlocked(absData, stdin)
		defer st.Lock()
		np := os.Getenv("NANO_VAULT_NEW_PASS")
		if np == "" {
			fmt.Fprint(os.Stderr, tr("新主密码: ", "New master password: "))
			line, _ := stdin.ReadString('\n')
			np = strings.TrimRight(line, "\r\n")
		}
		if err := st.ChangePassword(np); err != nil {
			fatal(tr("修改主密码失败: %s", "Failed to change master password: %s"), trErr(err))
		}
		fmt.Println(tr("主密码已更新，保险库已用新密钥重新加密。", "Master password updated and vault re-encrypted."))
	default:
		fatal(tr("未知 vault 子命令 %q", "unknown vault subcommand %q"), sub)
	}
}

func cmdVaultByRef(sub, absData, ref string) {
	stdin := bufio.NewReader(os.Stdin)
	st := vaultOpenUnlocked(absData, stdin)
	defer st.Lock()
	e, err := vaultFind(st, ref)
	if err != nil {
		fatal("%s", trErr(err))
	}
	if sub == "rm" {
		ok, err := st.Delete(e.ID)
		if err != nil || !ok {
			fatal(tr("删除失败: %s", "Delete failed: %s"), trErr(err))
		}
		fmt.Printf(tr("已删除条目 %s (%s)\n", "Deleted entry %s (%s)\n"), e.ID, e.Title)
		return
	}
	fmt.Printf(tr("ID: %s\n标题: %s\n用户名: %s\n密码: %s\nURL: %s\n备注: %s\n", "ID: %s\nTitle: %s\nUsername: %s\nPassword: %s\nURL: %s\nNotes: %s\n"), e.ID, e.Title, e.Username, e.Password, e.URL, e.Notes)
	vaultPrintTOTP(st, e.ID)
}
