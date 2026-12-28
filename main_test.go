package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestモックOllamaでのStep1からStep3の一連の動作(t *testing.T) {
	tools, err := parseToolsConfig(defaultToolsTemplate)
	if err != nil {
		t.Fatalf("failed to parse default tools template: %v", err)
	}

	var capturedStep1Prompt string

	// モックサーバーの起動
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			http.NotFound(w, r)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		var req GenerateRequest
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		if !req.Stream {
			capturedStep1Prompt = req.Prompt
			// Step 1: ツール判定のレスポンス (rg を返す)
			resp := GenerateResponse{
				Response: "rg",
				Done:     true,
			}
			json.NewEncoder(w).Encode(resp)
		} else {
			// Step 3: ストリーミングレスポンス
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")

			chunks := []string{
				"### コマンド例\n```bash\nrg --type-not md 'keyword'\n```\n\n",
				"### オプション・引数の解説\n- `--type-not`: 指定した拡張子を除外\n",
				"### ポイント\nripgrepを使うと高速に検索できます。\n",
			}

			for _, chunk := range chunks {
				resp := GenerateResponse{
					Response: chunk,
					Done:     false,
				}
				json.NewEncoder(w).Encode(resp)
				flusher.Flush()
			}
			json.NewEncoder(w).Encode(GenerateResponse{Done: true})
			flusher.Flush()
		}
	}))
	defer server.Close()

	// Step 1 テスト
	client := &http.Client{}
	tool, err := step1DetermineTool(client, server.URL, "test-model", "特定の拡張子を除外して検索したい", tools)
	if err != nil {
		t.Fatalf("step1DetermineTool failed: %v", err)
	}
	if tool != "rg" {
		t.Errorf("expected tool 'rg', got '%s'", tool)
	}
	if !strings.Contains(capturedStep1Prompt, "- rg: ripgrep (高速文字列検索)") {
		t.Errorf("expected step1 prompt to contain configured tools, got:\n%s", capturedStep1Prompt)
	}

	// Step 2 テスト
	help := step2GetHelpContext("standard", tools)
	if help != "" {
		t.Errorf("expected empty help for standard, got '%s'", help)
	}

	// Step 3 テスト
	err = step3StreamCommand(server.URL, "test-model", "特定の拡張子を除外して検索したい", "rg", "")
	if err != nil {
		t.Fatalf("step3StreamCommand failed: %v", err)
	}
}

func Testツール一覧が空の場合はstandardを返す(t *testing.T) {
	tool, err := step1DetermineTool(&http.Client{}, "http://invalid.local", "test-model", "何かしたい", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if tool != "standard" {
		t.Errorf("expected 'standard', got '%s'", tool)
	}
}

func Testツール設定ファイルの読み込み(t *testing.T) {
	t.Run("設定ファイルが無い場合はテンプレートから新規作成する", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", tmpDir)

		tools, err := loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		if len(tools) == 0 {
			t.Fatal("expected default tools to be non-empty")
		}
		fd, ok := findTool(tools, "fd")
		if !ok {
			t.Fatal("expected 'fd' in default tools")
		}
		if len(fd.Aliases) == 0 || fd.Aliases[0] != "fdfind" {
			t.Errorf("expected 'fdfind' alias for fd, got %v", fd.Aliases)
		}

		// 設定ファイルがテンプレートから新規作成されていることを確認
		createdPath := filepath.Join(tmpDir, "askcmd", "tools.json")
		createdBytes, err := os.ReadFile(createdPath)
		if err != nil {
			t.Fatalf("expected tools.json to be created at %s: %v", createdPath, err)
		}
		if string(createdBytes) != string(defaultToolsTemplate) {
			t.Errorf("created tools.json does not match template")
		}
	})

	t.Run("既存の設定ファイルがある場合は上書きせず読み込む", func(t *testing.T) {
		tmpDir := t.TempDir()
		askcmdDir := filepath.Join(tmpDir, "askcmd")
		if err := os.MkdirAll(askcmdDir, 0o755); err != nil {
			t.Fatalf("failed to create config dir: %v", err)
		}
		cfgPath := filepath.Join(askcmdDir, "tools.json")
		content := `{"tools": [{"name": "delta", "description": "シンタックスハイライト付きdiff"}]}`
		if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
			t.Fatalf("failed to write user config: %v", err)
		}

		t.Setenv("XDG_CONFIG_HOME", tmpDir)
		tools, err := loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		if len(tools) != 1 || tools[0].Name != "delta" {
			t.Errorf("unexpected tools loaded: %+v", tools)
		}

		// 既存ファイルが上書きされていないことを確認
		afterBytes, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatalf("failed to read back user config: %v", err)
		}
		if string(afterBytes) != content {
			t.Errorf("expected existing config to remain unchanged, got %s", string(afterBytes))
		}
	})

	t.Run("不正なJSONの場合はエラーを返す", func(t *testing.T) {
		tmpDir := t.TempDir()
		askcmdDir := filepath.Join(tmpDir, "askcmd")
		if err := os.MkdirAll(askcmdDir, 0o755); err != nil {
			t.Fatalf("failed to create config dir: %v", err)
		}
		cfgPath := filepath.Join(askcmdDir, "tools.json")
		if err := os.WriteFile(cfgPath, []byte(`{invalid`), 0o600); err != nil {
			t.Fatalf("failed to write broken config: %v", err)
		}

		t.Setenv("XDG_CONFIG_HOME", tmpDir)
		if _, err := loadToolsConfig(); err == nil {
			t.Fatal("expected error for invalid JSON, got nil")
		}
	})

	t.Run("ツール名が空の場合はエラーを返す", func(t *testing.T) {
		if _, err := parseToolsConfig([]byte(`{"tools": [{"name": "  ", "description": "desc"}]}`)); err == nil {
			t.Fatal("expected error for empty tool name, got nil")
		}
	})
}

func TestOllamaベースURLの正規化(t *testing.T) {
	orig := os.Getenv("OLLAMA_HOST")
	defer os.Setenv("OLLAMA_HOST", orig)

	os.Setenv("OLLAMA_HOST", "")
	if u := getOllamaBaseURL(); u != "http://localhost:11434" {
		t.Errorf("expected default http://localhost:11434, got %s", u)
	}

	os.Setenv("OLLAMA_HOST", "192.168.1.100:11434")
	if u := getOllamaBaseURL(); u != "http://192.168.1.100:11434" {
		t.Errorf("expected http://192.168.1.100:11434, got %s", u)
	}

	os.Setenv("OLLAMA_HOST", "http://192.168.1.100:11434/")
	if u := getOllamaBaseURL(); u != "http://192.168.1.100:11434" {
		t.Errorf("expected http://192.168.1.100:11434, got %s", u)
	}

	os.Setenv("OLLAMA_HOST", ":11434")
	if u := getOllamaBaseURL(); u != "http://localhost:11434" {
		t.Errorf("expected http://localhost:11434, got %s", u)
	}
}

func Testツール管理コマンド(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", tmpDir)

	t.Run("一覧表示で未作成の設定ファイルをテンプレートから生成して表示する", func(t *testing.T) {
		var out bytes.Buffer
		if err := runToolsCommand([]string{"list"}, &out); err != nil {
			t.Fatalf("tools list failed: %v", err)
		}
		if !strings.Contains(out.String(), "rg") || !strings.Contains(out.String(), "[aliases: fdfind]") {
			t.Errorf("unexpected list output:\n%s", out.String())
		}
	})

	t.Run("ツールを追加でき重複や予約語はエラーになる", func(t *testing.T) {
		var out bytes.Buffer
		if err := runToolsCommand([]string{"add", "yq", "YAMLデータのパース・加工", "--aliases", "yq4,yq-go"}, &out); err != nil {
			t.Fatalf("tools add failed: %v", err)
		}
		if !strings.Contains(out.String(), "ツール 'yq' を追加しました。") {
			t.Errorf("unexpected add output: %s", out.String())
		}

		tools, err := loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		yq, ok := findTool(tools, "yq")
		if !ok {
			t.Fatal("expected 'yq' to be saved in config")
		}
		if yq.Description != "YAMLデータのパース・加工" || len(yq.Aliases) != 2 || yq.Aliases[0] != "yq4" || yq.Aliases[1] != "yq-go" {
			t.Errorf("unexpected yq entry: %+v", yq)
		}

		// 重複追加はエラー
		if err := runToolsCommand([]string{"add", "yq", "重複"}, &out); err == nil {
			t.Fatal("expected duplicate add error, got nil")
		}
		// 予約語 standard の追加はエラー
		if err := runToolsCommand([]string{"add", "standard", "予約語"}, &out); err == nil {
			t.Fatal("expected reserved name error, got nil")
		}
	})

	t.Run("登録済みツールの説明・エイリアス・名前を編集できる", func(t *testing.T) {
		var out bytes.Buffer
		if err := runToolsCommand([]string{"edit", "yq", "--description", "YAML/JSONプロセッサ", "--aliases", ""}, &out); err != nil {
			t.Fatalf("tools edit failed: %v", err)
		}
		tools, err := loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		yq, ok := findTool(tools, "yq")
		if !ok || yq.Description != "YAML/JSONプロセッサ" || len(yq.Aliases) != 0 {
			t.Errorf("unexpected yq after edit: %+v", yq)
		}

		// 位置引数での説明変更 + リネーム
		out.Reset()
		if err := runToolsCommand([]string{"edit", "yq", "リネーム後の説明", "--name", "yq-cli"}, &out); err != nil {
			t.Fatalf("tools edit rename failed: %v", err)
		}
		tools, err = loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		if _, exists := findTool(tools, "yq"); exists {
			t.Fatal("expected old name 'yq' to be removed after rename")
		}
		yqRenamed, ok := findTool(tools, "yq-cli")
		if !ok || yqRenamed.Description != "リネーム後の説明" {
			t.Errorf("unexpected renamed tool: %+v", yqRenamed)
		}

		// 変更内容未指定はエラー
		if err := runToolsCommand([]string{"edit", "yq-cli"}, &out); err == nil {
			t.Fatal("expected error when no edit options provided, got nil")
		}
	})

	t.Run("登録済みツールを削除でき存在しないツールはエラーになる", func(t *testing.T) {
		var out bytes.Buffer
		if err := runToolsCommand([]string{"remove", "yq-cli"}, &out); err != nil {
			t.Fatalf("tools remove failed: %v", err)
		}
		if !strings.Contains(out.String(), "ツール 'yq-cli' を削除しました。") {
			t.Errorf("unexpected remove output: %s", out.String())
		}
		tools, err := loadToolsConfig()
		if err != nil {
			t.Fatalf("loadToolsConfig failed: %v", err)
		}
		if _, exists := findTool(tools, "yq-cli"); exists {
			t.Fatal("expected 'yq-cli' to be deleted from config")
		}

		// 存在しないツールの削除はエラー
		if err := runToolsCommand([]string{"remove", "not-found"}, &out); err == nil {
			t.Fatal("expected error when removing nonexistent tool, got nil")
		}
	})
}
