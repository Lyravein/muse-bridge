// Command muse-smoke runs a live verification against muse.ai using real cookies.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"muse-bridge/internal/config"
	"muse-bridge/internal/dnsfix"
	"muse-bridge/internal/muse"
	"muse-bridge/internal/session"
	"muse-bridge/internal/store"
	"muse-bridge/internal/tools"
)

func main() {
	dnsfix.InstallDefaultResolver("")

	cookieStr := flag.String("cookies", "", "Raw Cookie header, JSON object, or path to cookie JSON file")
	probeUpload := flag.Bool("probe-upload", false, "Probe experimental /fs/write workspace upload support")
	skipImage := flag.Bool("skip-image", false, "Skip live text-to-image generation test")
	flag.Parse()

	rawInput := *cookieStr
	if rawInput == "" {
		rawInput = os.Getenv("MUSE_COOKIES")
	}
	if rawInput == "" {
		log.Fatal("missing -cookies flag or MUSE_COOKIES env var")
	}
	if info, err := os.Stat(rawInput); err == nil && !info.IsDir() {
		b, err := os.ReadFile(rawInput)
		if err != nil {
			log.Fatalf("read cookies file: %v", err)
		}
		rawInput = string(b)
	}

	var rawJSON json.RawMessage
	if len(rawInput) > 0 && (rawInput[0] == '{' || rawInput[0] == '[') {
		rawJSON = json.RawMessage(rawInput)
	} else {
		rawJSON, _ = json.Marshal(rawInput)
	}
	cookies, expires, err := muse.ParseCookiesInput(rawJSON)
	if err != nil {
		log.Fatalf("parse cookies: %v", err)
	}

	tmpDir, err := os.MkdirTemp("", "muse-smoke-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	cfg, err := config.Load(tmpDir)
	if err != nil {
		log.Fatal(err)
	}
	st, err := store.Open(tmpDir, 20)
	if err != nil {
		log.Fatal(err)
	}
	client, err := muse.NewDirectClient(cfg, st)
	if err != nil {
		log.Fatal(err)
	}
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	fmt.Println("[1/5] Updating cookies and verifying bootstrap + Noise tunnel...")
	if _, err := client.UpdateCookies(ctx, cookies, expires, false); err != nil {
		log.Fatalf("UpdateCookies failed: %v", err)
	}
	snap, err := client.TestConnection(ctx)
	if err != nil {
		log.Fatalf("TestConnection failed: %v", err)
	}
	fmt.Printf("Connected OK (vm_id=%s vm_state=%s)\n", snap.VMID, snap.VMState)

	fmt.Println("[2/5] Testing chat mode in isolated side chat...")
	chatSid, err := client.StartSideChat(ctx, "muse-smoke-chat")
	if err != nil {
		log.Fatalf("StartSideChat (chat) failed: %v", err)
	}
	defer func() { _ = client.DeleteSideChat(context.Background(), chatSid) }()
	chatRes, err := client.SendChat(ctx, chatSid, "Reply briefly: smoke-ok", nil, nil)
	if err != nil {
		log.Fatalf("SendChat (chat) failed: %v", err)
	}
	fmt.Printf("Chat reply (%d chars): %.120s\n", len(chatRes.Text), chatRes.Text)

	fmt.Println("[3/5] Testing code mode + emulated <muse_tool_call> extraction...")
	codeSid, err := client.StartSideChat(ctx, "muse-smoke-code")
	if err != nil {
		log.Fatalf("StartSideChat (code) failed: %v", err)
	}
	defer func() { _ = client.DeleteSideChat(context.Background(), codeSid) }()
	toolDefs := []tools.ToolDef{{
		Name:        "read_file",
		Description: "Read a file from the local workspace.",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"path": map[string]any{"type": "string"}},
			"required":   []string{"path"},
		},
	}}
	codePrompt := tools.BuildPrompt(tools.PromptOptions{
		Mode:              config.ModeCode,
		IsNewSession:      true,
		Tools:             toolDefs,
		ToolChoice:        tools.ToolChoice{Mode: tools.ChoiceFunction, ForcedName: "read_file"},
		ParallelToolCalls: false,
		IncludeTools:      true,
		Turns:             []session.Turn{{Role: "user", Text: "Read go.mod now."}},
	})
	codeRes, err := client.SendChat(ctx, codeSid, codePrompt, nil, nil)
	if err != nil {
		log.Fatalf("SendChat (code) failed: %v", err)
	}
	calls, _, repaired, parseErr := tools.ParseAndRepair(codeRes.Text, toolDefs, tools.ToolChoice{Mode: tools.ChoiceFunction, ForcedName: "read_file"}, false)
	fmt.Printf("Code reply parsed=%d repaired=%v err=%v\n", len(calls), repaired, parseErr)

	if !*skipImage {
		fmt.Println("[4/5] Testing text-to-image generation...")
		imgSid, err := client.StartSideChat(ctx, "muse-smoke-image")
		if err != nil {
			log.Fatalf("StartSideChat (image) failed: %v", err)
		}
		defer func() { _ = client.DeleteSideChat(context.Background(), imgSid) }()
		imgRes, err := client.GenerateImage(ctx, imgSid, "Generate an image: minimal geometric prism on drafting paper", nil)
		if err != nil {
			log.Fatalf("GenerateImage failed: %v", err)
		}
		outFile := filepath.Join(tmpDir, "smoke.bin")
		_ = os.WriteFile(outFile, imgRes.Data, 0o600)
		fmt.Printf("Image OK (%d bytes, mime=%s)\n", len(imgRes.Data), imgRes.MIME)
	} else {
		fmt.Println("[4/5] Skipped text-to-image (-skip-image).")
	}

	if *probeUpload {
		fmt.Println("[5/5] Probing experimental /fs/write workspace upload...")
		err := client.UploadWorkspaceFile(ctx, "/workspace/smoke_probe.txt", []byte("muse-smoke"))
		if errors.Is(err, muse.ErrUploadUnsupported) {
			fmt.Printf("Upload probe result: UNSUPPORTED (%v) -> vision/edit routes will explicitly return HTTP 501.\n", err)
		} else if err != nil {
			fmt.Printf("Upload probe error: %v\n", err)
		} else {
			fmt.Println("Upload probe result: ACCEPTED (/fs/write succeeded).")
		}
	} else {
		fmt.Println("[5/5] Skipped upload probe (pass -probe-upload to test /fs/write).")
	}
}
