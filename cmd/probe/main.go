// probe is a diagnostic tool for AutoDeepAI: validates credentials, the model
// catalog and one real inference.
//
//	go run ./cmd/probe -prompt "hello"
//	go run ./cmd/probe -key <api-key> -model glm-5.3-flash -stream
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"autodeepai/internal/core/credimport"
	"autodeepai/internal/core/model"
	"autodeepai/internal/protocol/sse"
	"autodeepai/internal/upstream/deepai"
)

func main() {
	var (
		dir       = flag.String("dir", "", "DeepAI Code data directory (auto-detected when empty)")
		key       = flag.String("key", "", "use the given API key directly (reads desktop credentials when empty)")
		modelFlag = flag.String("model", "", "model to test (uses the catalog default when empty)")
		prompt    = flag.String("prompt", "", "when set, run one chat test")
		stream    = flag.Bool("stream", false, "whether the chat test uses streaming")
		usage     = flag.Bool("usage", false, "query Theos quota and usage summary")
	)
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	client := deepai.NewClient()
	fmt.Println("upstream:", client.Origin)
	if client.Machine == "" {
		fmt.Println("machine fingerprint: unavailable (free Theos may be rejected)")
	} else {
		fmt.Println("machine fingerprint:", client.Machine)
	}

	acct := resolveAccount(*dir, *key)
	if acct == nil {
		fmt.Println("no account found: sign in on the desktop client first, or pass an API key with -key")
		os.Exit(1)
	}
	fmt.Printf("account: %s (username=%s, key=%s)\n", acct.Name, acct.Username, deepai.MaskSecret(acct.APIKey))

	models, def, err := client.FetchModels(ctx, acct)
	if err != nil {
		fmt.Println("model catalog fetch failed:", err)
		os.Exit(1)
	}
	if *modelFlag == "" {
		*modelFlag = def
	}
	fmt.Printf("model catalog: %d, default %s\n", len(models), def)
	for _, m := range models {
		mark := " "
		if m.ID == *modelFlag {
			mark = "*"
		}
		api := m.API
		if api == "" {
			api = "chat"
		}
		fmt.Printf(" %s %-22s %-24s %-6s theos=%-4s ctx=%-8d api=%s\n",
			mark, m.ID, m.Name, plan(m), price(m), m.ContextWindow, api)
	}

	if *usage {
		al, err := client.Theos(ctx, acct)
		if err != nil {
			fmt.Println("Theos query failed:", err)
		} else {
			fmt.Printf("Theos: enabled=%v balance=%s granted=%s refresh_at=%s lane=%d\n",
				al.Enabled, al.Balance, al.Granted, al.RefreshAt, al.LaneVersion)
		}
		us, err := client.UsageSummary(ctx, acct)
		if err != nil {
			fmt.Println("usage query failed:", err)
		} else {
			b, _ := json.Marshal(us)
			fmt.Println("usage:", string(b))
		}
	}

	if *prompt == "" {
		return
	}

	payload := map[string]any{
		"model":    *modelFlag,
		"stream":   *stream,
		"messages": []any{map[string]any{"role": "user", "content": *prompt}},
	}
	body, _ := json.Marshal(payload)
	path := model.PathChat
	if m, ok := find(models, *modelFlag); ok && m.IsResponses() {
		path = model.PathResponses
		fmt.Println("note: this model uses the /responses endpoint; probe only supports the chat request body")
	}

	resp, err := client.OpenModel(ctx, acct, path, body, "")
	if err != nil {
		fmt.Println("request failed:", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	fmt.Println("HTTP", resp.StatusCode)

	if !*stream {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		var out map[string]any
		if json.Unmarshal(raw, &out) == nil {
			pretty, _ := json.MarshalIndent(out, "", "  ")
			fmt.Println(string(pretty))
		} else {
			fmt.Println(string(raw))
		}
		return
	}

	fmt.Println("--- stream ---")
	_ = sse.Decode(resp.Body, func(ev sse.Event) error {
		if ev.Data == "[DONE]" {
			fmt.Println("[DONE]")
			return nil
		}
		fmt.Println(ev.Data)
		return nil
	})
}

func resolveAccount(dir, key string) *model.Account {
	if key != "" {
		acct, err := credimport.AccountFromAPIKey(key, "", "probe", false)
		if err != nil {
			fmt.Println("invalid API key:", err)
			return nil
		}
		return acct
	}
	results, err := credimport.ImportAllFromDesktop(dir)
	if err != nil {
		return nil
	}
	if len(results) == 0 {
		return nil
	}
	return results[0].Account
}

func find(models []model.Model, id string) (model.Model, bool) {
	for _, m := range models {
		if m.ID == id {
			return m, true
		}
	}
	return model.Model{}, false
}

func plan(m model.Model) string {
	if m.Premier {
		return "premier"
	}
	return "free"
}

func price(m model.Model) string {
	if m.TheosPerRequest == "" {
		return "?"
	}
	return m.TheosPerRequest
}
