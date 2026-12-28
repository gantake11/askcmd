package main

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func printOllamaError(baseURL, model string, err error) {
	fmt.Fprintf(os.Stderr, "エラー: Ollama (%s) への接続・生成に失敗しました。\n", baseURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "詳細: %v\n\n", err)
	}
	fmt.Fprintln(os.Stderr, "【確認事項】")
	fmt.Fprintln(os.Stderr, "1. Ubuntu側でOllamaが起動しているか確認してください:")
	fmt.Fprintln(os.Stderr, "   systemctl status ollama  (手動起動の場合は 'ollama serve')")
	fmt.Fprintf(os.Stderr, "2. モデル '%s' が準備されているか確認してください:\n", model)
	fmt.Fprintf(os.Stderr, "   ollama list\n")
	fmt.Fprintf(os.Stderr, "   ollama pull %s\n", model)
	fmt.Fprintln(os.Stderr, "3. 接続先を変更したい場合は環境変数 OLLAMA_HOST を設定してください (デフォルト: http://localhost:11434):")
	fmt.Fprintln(os.Stderr, "   export OLLAMA_HOST=\"http://localhost:11434\"")
}

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

//go:embed tools.template.json
var defaultToolsTemplate []byte

type ToolConfig struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Aliases     []string `json:"aliases,omitempty"`
}

type ToolsConfig struct {
	Tools []ToolConfig `json:"tools"`
}

func parseToolsConfig(data []byte) ([]ToolConfig, error) {
	var cfg ToolsConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}

	tools := make([]ToolConfig, 0, len(cfg.Tools))
	for i, t := range cfg.Tools {
		name := strings.ToLower(strings.TrimSpace(t.Name))
		if name == "" {
			return nil, fmt.Errorf("tools[%d]: name が空です", i)
		}
		var aliases []string
		for _, a := range t.Aliases {
			a = strings.TrimSpace(a)
			if a != "" {
				aliases = append(aliases, a)
			}
		}
		tools = append(tools, ToolConfig{
			Name:        name,
			Description: strings.TrimSpace(t.Description),
			Aliases:     aliases,
		})
	}
	return tools, nil
}

func loadToolsConfigFromPath(path string) ([]ToolConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	tools, err := parseToolsConfig(data)
	if err != nil {
		return nil, fmt.Errorf("%s の解析に失敗しました: %w", path, err)
	}
	return tools, nil
}

func getUserToolsConfigPath() (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("ユーザー設定ディレクトリの取得に失敗しました: %w", err)
	}
	return filepath.Join(configDir, "askcmd", "tools.json"), nil
}

func loadToolsConfig() ([]ToolConfig, error) {
	configPath, err := getUserToolsConfigPath()
	if err != nil {
		return nil, err
	}

	tools, err := loadToolsConfigFromPath(configPath)
	if err == nil {
		return tools, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	// 設定ファイルが存在しない場合はテンプレートから新規作成する
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return nil, fmt.Errorf("設定ディレクトリの作成に失敗しました: %w", err)
	}
	if err := os.WriteFile(configPath, defaultToolsTemplate, 0o644); err != nil {
		return nil, fmt.Errorf("設定ファイルの作成に失敗しました (%s): %w", configPath, err)
	}

	return parseToolsConfig(defaultToolsTemplate)
}

func saveToolsConfig(path string, tools []ToolConfig) error {
	data, err := json.MarshalIndent(ToolsConfig{Tools: tools}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("設定ディレクトリの作成に失敗しました: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("設定ファイルの保存に失敗しました (%s): %w", path, err)
	}
	return nil
}

func parseAliases(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	var aliases []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			aliases = append(aliases, p)
		}
	}
	return aliases
}

func addTool(tools []ToolConfig, tool ToolConfig) ([]ToolConfig, error) {
	name := strings.ToLower(strings.TrimSpace(tool.Name))
	if name == "" {
		return nil, fmt.Errorf("ツール名を指定してください")
	}
	if name == "standard" {
		return nil, fmt.Errorf("'standard' は予約語のため登録できません")
	}
	if _, exists := findTool(tools, name); exists {
		return nil, fmt.Errorf("ツール '%s' は既に登録されています（変更する場合は 'askcmd tools edit %s ...' を使用してください）", name, name)
	}

	var aliases []string
	for _, a := range tool.Aliases {
		a = strings.TrimSpace(a)
		if a != "" {
			aliases = append(aliases, a)
		}
	}

	next := make([]ToolConfig, len(tools), len(tools)+1)
	copy(next, tools)
	next = append(next, ToolConfig{
		Name:        name,
		Description: strings.TrimSpace(tool.Description),
		Aliases:     aliases,
	})
	return next, nil
}

func editTool(tools []ToolConfig, targetName string, newName *string, description *string, aliases *[]string) ([]ToolConfig, error) {
	target := strings.ToLower(strings.TrimSpace(targetName))
	idx := -1
	for i, t := range tools {
		if t.Name == target {
			idx = i
			break
		}
	}
	if idx == -1 {
		return nil, fmt.Errorf("ツール '%s' は登録されていません", targetName)
	}

	updated := tools[idx]
	if newName != nil {
		n := strings.ToLower(strings.TrimSpace(*newName))
		if n == "" {
			return nil, fmt.Errorf("新しいツール名が空です")
		}
		if n == "standard" {
			return nil, fmt.Errorf("'standard' は予約語のため使用できません")
		}
		if n != updated.Name {
			if _, exists := findTool(tools, n); exists {
				return nil, fmt.Errorf("ツール '%s' は既に登録されています", n)
			}
		}
		updated.Name = n
	}
	if description != nil {
		updated.Description = strings.TrimSpace(*description)
	}
	if aliases != nil {
		var cleaned []string
		for _, a := range *aliases {
			a = strings.TrimSpace(a)
			if a != "" {
				cleaned = append(cleaned, a)
			}
		}
		updated.Aliases = cleaned
	}

	next := make([]ToolConfig, len(tools))
	copy(next, tools)
	next[idx] = updated
	return next, nil
}

func removeTool(tools []ToolConfig, targetName string) ([]ToolConfig, error) {
	target := strings.ToLower(strings.TrimSpace(targetName))
	idx := -1
	for i, t := range tools {
		if t.Name == target {
			idx = i
			break
		}
	}
	if idx == -1 {
		return nil, fmt.Errorf("ツール '%s' は登録されていません", targetName)
	}

	next := make([]ToolConfig, 0, len(tools)-1)
	next = append(next, tools[:idx]...)
	next = append(next, tools[idx+1:]...)
	return next, nil
}

func printToolsUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: askcmd tools <サブコマンド> [引数]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "ユーザー設定ファイルの標準外CLIツール一覧を管理します。")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "サブコマンド:")
	fmt.Fprintln(w, "  list (ls)                                     登録済みCLIツールの一覧を表示")
	fmt.Fprintln(w, "  add <名前> <説明> [--aliases a,b]             CLIツールを追加")
	fmt.Fprintln(w, "  edit <名前> [<説明>] [-d <説明>] [-a <a,b>] [-n <新名前>]")
	fmt.Fprintln(w, "                                                登録済みCLIツールを編集")
	fmt.Fprintln(w, "  remove (rm, delete) <名前>                    登録済みCLIツールを削除")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "例:")
	fmt.Fprintln(w, "  askcmd tools list")
	fmt.Fprintln(w, "  askcmd tools add yq \"YAMLデータのパース・加工\"")
	fmt.Fprintln(w, "  askcmd tools add fd \"fd-find (高速ファイル検索)\" --aliases fdfind")
	fmt.Fprintln(w, "  askcmd tools edit yq --description \"YAML/JSON/XMLプロセッサ\"")
	fmt.Fprintln(w, "  askcmd tools edit fd --aliases fdfind,fd-find")
	fmt.Fprintln(w, "  askcmd tools remove yq")
}

// parseFlagValue parses --flag=val, --flag val, -f=val, -f val from args at index i.
func parseFlagValue(args []string, i int, longName, shortName string) (val string, nextIdx int, matched bool, err error) {
	arg := args[i]
	prefixes := []string{longName}
	if shortName != "" {
		prefixes = append(prefixes, shortName)
	}
	for _, p := range prefixes {
		if arg == p {
			if i+1 >= len(args) {
				return "", i, true, fmt.Errorf("オプション %s には値が必要です", p)
			}
			return args[i+1], i + 1, true, nil
		}
		if strings.HasPrefix(arg, p+"=") {
			return strings.TrimPrefix(arg, p+"="), i, true, nil
		}
	}
	return "", i, false, nil
}

func runToolsCommand(args []string, stdout io.Writer) error {
	subcmd := "list"
	var subArgs []string
	if len(args) > 0 {
		subcmd = args[0]
		subArgs = args[1:]
	}

	switch subcmd {
	case "-h", "--help", "help":
		printToolsUsage(stdout)
		return nil

	case "list", "ls":
		if len(subArgs) > 0 {
			return fmt.Errorf("list コマンドに不要な引数があります: %s", strings.Join(subArgs, " "))
		}
		configPath, err := getUserToolsConfigPath()
		if err != nil {
			return err
		}
		tools, err := loadToolsConfig()
		if err != nil {
			return err
		}

		fmt.Fprintf(stdout, "設定ファイル: %s\n\n", configPath)
		if len(tools) == 0 {
			fmt.Fprintln(stdout, "登録されているCLIツールはありません。")
			return nil
		}

		maxNameLen := 0
		for _, t := range tools {
			if len(t.Name) > maxNameLen {
				maxNameLen = len(t.Name)
			}
		}

		fmt.Fprintf(stdout, "登録されているCLIツール (%d件):\n", len(tools))
		for _, t := range tools {
			pad := strings.Repeat(" ", maxNameLen-len(t.Name))
			desc := t.Description
			if desc == "" {
				desc = "(説明なし)"
			}
			if len(t.Aliases) > 0 {
				fmt.Fprintf(stdout, "  %s%s : %s [aliases: %s]\n", t.Name, pad, desc, strings.Join(t.Aliases, ", "))
			} else {
				fmt.Fprintf(stdout, "  %s%s : %s\n", t.Name, pad, desc)
			}
		}
		return nil

	case "add":
		var pos []string
		var descFlag *string
		var aliasesFlag *string
		for i := 0; i < len(subArgs); i++ {
			if subArgs[i] == "-h" || subArgs[i] == "--help" {
				printToolsUsage(stdout)
				return nil
			}
			if v, next, ok, err := parseFlagValue(subArgs, i, "--description", "-d"); ok {
				if err != nil {
					return err
				}
				val := v
				descFlag = &val
				i = next
				continue
			}
			if v, next, ok, err := parseFlagValue(subArgs, i, "--aliases", "-a"); ok {
				if err != nil {
					return err
				}
				val := v
				aliasesFlag = &val
				i = next
				continue
			}
			if strings.HasPrefix(subArgs[i], "-") {
				return fmt.Errorf("不明なオプション: %s", subArgs[i])
			}
			pos = append(pos, subArgs[i])
		}

		if len(pos) < 1 {
			return fmt.Errorf("使い方: askcmd tools add <名前> <説明> [--aliases a,b]")
		}
		name := pos[0]
		desc := ""
		if descFlag != nil {
			desc = *descFlag
		} else if len(pos) >= 2 {
			desc = strings.Join(pos[1:], " ")
		}
		if strings.TrimSpace(desc) == "" {
			return fmt.Errorf("説明を指定してください。例: askcmd tools add %s \"ツールの説明\"", name)
		}

		var aliases []string
		if aliasesFlag != nil {
			aliases = parseAliases(*aliasesFlag)
		}

		configPath, err := getUserToolsConfigPath()
		if err != nil {
			return err
		}
		tools, err := loadToolsConfig()
		if err != nil {
			return err
		}
		updated, err := addTool(tools, ToolConfig{
			Name:        name,
			Description: desc,
			Aliases:     aliases,
		})
		if err != nil {
			return err
		}
		if err := saveToolsConfig(configPath, updated); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "ツール '%s' を追加しました。\n", strings.ToLower(strings.TrimSpace(name)))
		return nil

	case "edit":
		var pos []string
		var descFlag *string
		var aliasesFlag *string
		var newNameFlag *string
		for i := 0; i < len(subArgs); i++ {
			if subArgs[i] == "-h" || subArgs[i] == "--help" {
				printToolsUsage(stdout)
				return nil
			}
			if v, next, ok, err := parseFlagValue(subArgs, i, "--description", "-d"); ok {
				if err != nil {
					return err
				}
				val := v
				descFlag = &val
				i = next
				continue
			}
			if v, next, ok, err := parseFlagValue(subArgs, i, "--aliases", "-a"); ok {
				if err != nil {
					return err
				}
				val := v
				aliasesFlag = &val
				i = next
				continue
			}
			if v, next, ok, err := parseFlagValue(subArgs, i, "--name", "-n"); ok {
				if err != nil {
					return err
				}
				val := v
				newNameFlag = &val
				i = next
				continue
			}
			if strings.HasPrefix(subArgs[i], "-") {
				return fmt.Errorf("不明なオプション: %s", subArgs[i])
			}
			pos = append(pos, subArgs[i])
		}

		if len(pos) < 1 {
			return fmt.Errorf("使い方: askcmd tools edit <名前> [<説明>] [-d <説明>] [-a <a,b>] [-n <新名前>]")
		}
		targetName := pos[0]
		if descFlag == nil && len(pos) >= 2 {
			val := strings.Join(pos[1:], " ")
			descFlag = &val
		}

		var aliasesPtr *[]string
		if aliasesFlag != nil {
			parsed := parseAliases(*aliasesFlag)
			aliasesPtr = &parsed
		}

		if newNameFlag == nil && descFlag == nil && aliasesPtr == nil {
			return fmt.Errorf("変更内容を指定してください（例: askcmd tools edit %s --description \"新しい説明\"）", targetName)
		}

		configPath, err := getUserToolsConfigPath()
		if err != nil {
			return err
		}
		tools, err := loadToolsConfig()
		if err != nil {
			return err
		}
		updated, err := editTool(tools, targetName, newNameFlag, descFlag, aliasesPtr)
		if err != nil {
			return err
		}
		if err := saveToolsConfig(configPath, updated); err != nil {
			return err
		}
		if newNameFlag != nil {
			fmt.Fprintf(stdout, "ツール '%s' を '%s' として更新しました。\n", strings.ToLower(strings.TrimSpace(targetName)), strings.ToLower(strings.TrimSpace(*newNameFlag)))
		} else {
			fmt.Fprintf(stdout, "ツール '%s' を更新しました。\n", strings.ToLower(strings.TrimSpace(targetName)))
		}
		return nil

	case "remove", "rm", "delete":
		if len(subArgs) == 1 && (subArgs[0] == "-h" || subArgs[0] == "--help") {
			printToolsUsage(stdout)
			return nil
		}
		if len(subArgs) != 1 {
			return fmt.Errorf("使い方: askcmd tools remove <名前>")
		}
		targetName := subArgs[0]

		configPath, err := getUserToolsConfigPath()
		if err != nil {
			return err
		}
		tools, err := loadToolsConfig()
		if err != nil {
			return err
		}
		updated, err := removeTool(tools, targetName)
		if err != nil {
			return err
		}
		if err := saveToolsConfig(configPath, updated); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "ツール '%s' を削除しました。\n", strings.ToLower(strings.TrimSpace(targetName)))
		return nil

	default:
		return fmt.Errorf("不明なサブコマンドです: '%s'（'askcmd tools --help' で使い方を確認してください）", subcmd)
	}
}

func findTool(tools []ToolConfig, name string) (ToolConfig, bool) {
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return ToolConfig{}, false
}

func formatToolsListForPrompt(tools []ToolConfig) string {
	var b strings.Builder
	for _, t := range tools {
		if t.Description != "" {
			fmt.Fprintf(&b, "- %s: %s\n", t.Name, t.Description)
		} else {
			fmt.Fprintf(&b, "- %s\n", t.Name)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

type GenerateRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`
	Stream bool   `json:"stream"`
}

type GenerateResponse struct {
	Response string `json:"response"`
	Done     bool   `json:"done"`
}

func getOllamaBaseURL() string {
	host := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if host == "" {
		return "http://localhost:11434"
	}
	if strings.HasPrefix(host, ":") {
		host = "localhost" + host
	}
	if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
		host = "http://" + host
	}
	return strings.TrimRight(host, "/")
}

func getModel() string {
	model := os.Getenv("ASKCMD_MODEL")
	if model == "" {
		return "qwen2.5-coder:7b"
	}
	return model
}

func printUsage() {
	fmt.Println("Usage: askcmd [オプション] <要望>")
	fmt.Println("       askcmd tools <list|add|edit|remove> [引数]")
	fmt.Println()
	fmt.Println("自然言語で実行したい処理を渡すと、最適なCLIコマンドとオプション解説を提示します。")
	fmt.Println()
	fmt.Println("サブコマンド:")
	fmt.Println("  tools          標準外CLIツール一覧の表示・追加・編集・削除")
	fmt.Println()
	fmt.Println("オプション:")
	fmt.Println("  -h, --help     ヘルプを表示")
	fmt.Println("  -v, --version  バージョン情報を表示")
	fmt.Println()
	fmt.Println("例:")
	fmt.Println("  askcmd \"特定の拡張子を除外して中身を検索したい\"")
	fmt.Println("  askcmd \"直近のコミット履歴をグラフ付きで見たい\"")
	fmt.Println("  askcmd tools list")
	fmt.Println("  askcmd tools add yq \"YAMLデータのパース・加工\"")
}

func step1DetermineTool(client *http.Client, baseURL, model, query string, tools []ToolConfig) (string, error) {
	if len(tools) == 0 {
		return "standard", nil
	}

	prompt := fmt.Sprintf(`あなたはCLIツールの専門家です。
以下のユーザーの要望に最も適したツール名を、下記のモダンツール候補リストから1単語のみで答えてください。
候補リストに適したツールがない場合や、標準的なLinuxコマンド（git, curl, tar, find, grep, ssh等）で十分な場合は「standard」と答えてください。
解説や余計な文字（マークダウンやクォート等）は一切含めず、ツール名のみを1行で出力してください。

【モダンツール候補リスト】
%s

【ユーザーの要望】
%s

【ツール名】`, formatToolsListForPrompt(tools), query)

	reqBody, err := json.Marshal(GenerateRequest{
		Model:  model,
		Prompt: prompt,
		Stream: false,
	})
	if err != nil {
		return "standard", err
	}

	req, err := http.NewRequest("POST", baseURL+"/api/generate", bytes.NewReader(reqBody))
	if err != nil {
		return "standard", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		errMsg := strings.TrimSpace(string(body))
		if errMsg != "" {
			return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, errMsg)
		}
		return "", fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	var genResp GenerateResponse
	if err := json.NewDecoder(resp.Body).Decode(&genResp); err != nil {
		return "standard", err
	}

	rawTool := strings.TrimSpace(genResp.Response)
	rawTool = strings.ToLower(rawTool)
	rawTool = strings.Trim(rawTool, "`'\" \n\r\t")
	fields := strings.Fields(rawTool)
	if len(fields) > 0 {
		rawTool = fields[0]
	}

	if _, ok := findTool(tools, rawTool); ok {
		return rawTool, nil
	}

	return "standard", nil
}

func step2GetHelpContext(toolName string, tools []ToolConfig) string {
	if toolName == "standard" {
		return ""
	}
	tool, ok := findTool(tools, toolName)
	if !ok {
		return ""
	}

	binPath, err := exec.LookPath(tool.Name)
	if err != nil {
		for _, alias := range tool.Aliases {
			if p, aliasErr := exec.LookPath(alias); aliasErr == nil {
				binPath = p
				err = nil
				break
			}
		}
	}
	if err != nil {
		return ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, "--help")
	out, err := cmd.Output()
	if err != nil {
		if len(out) == 0 {
			return ""
		}
	}

	scanner := bufio.NewScanner(bytes.NewReader(out))
	var lines []string
	lineCount := 0
	for scanner.Scan() && lineCount < 120 {
		lines = append(lines, scanner.Text())
		lineCount++
	}

	return strings.Join(lines, "\n")
}

func step3StreamCommand(baseURL, model, query, toolName, helpContext string) error {
	var promptBuilder strings.Builder
	promptBuilder.WriteString("あなたは親切で有能なCLIコマンド学習アシスタントです。\n")
	promptBuilder.WriteString("ユーザーの要望に対して、最適なCLIコマンドとそのオプション解説を提示してください。\n\n")

	if helpContext != "" {
		promptBuilder.WriteString(fmt.Sprintf("【参考: %s のヘルプ情報（抜粋）】\n```\n%s\n```\n\n", toolName, helpContext))
		promptBuilder.WriteString(fmt.Sprintf("上記のヘルプ情報を参考に、%s コマンドを活用した最適なコマンドラインを提示してください。\n\n", toolName))
	} else if toolName != "standard" {
		promptBuilder.WriteString(fmt.Sprintf("ユーザーの要望には「%s」コマンドが適しています。\n\n", toolName))
	}

	promptBuilder.WriteString("【ユーザーの要望】\n")
	promptBuilder.WriteString(query + "\n\n")

	promptBuilder.WriteString("【出力フォーマット】\n")
	promptBuilder.WriteString("以下の形式に従って、Markdown形式で分かりやすく日本語で出力してください。\n\n")
	promptBuilder.WriteString("### コマンド例\n")
	promptBuilder.WriteString("```bash\n")
	promptBuilder.WriteString("<実行可能なコマンド>\n")
	promptBuilder.WriteString("```\n\n")
	promptBuilder.WriteString("### オプション・引数の解説\n")
	promptBuilder.WriteString("- `<オプションや引数>`: <分かりやすい解説>\n\n")
	promptBuilder.WriteString("### ポイント\n")
	promptBuilder.WriteString("<コマンドの動作説明や実用的な注意点、代替案など>\n")

	reqBody, err := json.Marshal(GenerateRequest{
		Model:  model,
		Prompt: promptBuilder.String(),
		Stream: true,
	})
	if err != nil {
		return err
	}

	streamClient := &http.Client{}

	req, err := http.NewRequest("POST", baseURL+"/api/generate", bytes.NewReader(reqBody))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		errMsg := strings.TrimSpace(string(body))
		if errMsg != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, errMsg)
		}
		return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var genResp GenerateResponse
			if jsonErr := json.Unmarshal(line, &genResp); jsonErr == nil {
				os.Stdout.WriteString(genResp.Response)
				os.Stdout.Sync()
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return err
		}
	}
	os.Stdout.WriteString("\n")
	os.Stdout.Sync()

	return nil
}

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	switch os.Args[1] {
	case "-h", "--help", "help":
		printUsage()
		return
	case "-v", "--version", "version":
		fmt.Printf("askcmd %s (commit: %s, date: %s)\n", version, commit, date)
		return
	case "tools", "tool":
		if err := runToolsCommand(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "エラー: %v\n", err)
			os.Exit(1)
		}
		return
	}

	query := strings.Join(os.Args[1:], " ")
	baseURL := getOllamaBaseURL()
	model := getModel()

	tools, err := loadToolsConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "エラー: ツール設定ファイルの読み込みに失敗しました: %v\n", err)
		os.Exit(1)
	}

	// Step 1: ツールの動的判定
	step1Client := &http.Client{
		Timeout: 60 * time.Second,
	}

	toolName, err := step1DetermineTool(step1Client, baseURL, model, query, tools)
	if err != nil {
		printOllamaError(baseURL, model, err)
		os.Exit(1)
	}

	// Step 2: ヘルプ情報のコンテキスト注入
	helpContext := step2GetHelpContext(toolName, tools)

	// Step 3: コマンドと解説のストリーミング生成
	if err := step3StreamCommand(baseURL, model, query, toolName, helpContext); err != nil {
		printOllamaError(baseURL, model, err)
		os.Exit(1)
	}
}
