package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type SlackCommand struct {
	Token       string `json:"token"`
	UserName    string `json:"user_name"`
	Text        string `json:"text"`
	ResponseURL string `json:"response_url"`
}

type SlackResponse struct {
	ResponseType string `json:"response_type"`
	Text         string `json:"text"`
}

type WorkflowDispatch struct {
	Ref    string                 `json:"ref"`
	Inputs map[string]interface{} `json:"inputs"`
}

func sanitizeBranchName(branch string) string {
	sanitized := strings.ToLower(branch)
	sanitized = strings.NewReplacer(
		"/", "-",
		"_", "-",
		".", "-",
		" ", "-",
	).Replace(sanitized)

	var result strings.Builder
	for _, r := range sanitized {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result.WriteRune(r)
		}
	}
	sanitized = result.String()
	sanitized = strings.Trim(sanitized, "-")

	if len(sanitized) > 63 {
		sanitized = sanitized[:63]
	}
	sanitized = strings.TrimSuffix(sanitized, "-")
	return sanitized
}

func triggerGitHubWorkflow(branch, namespace, responseURL, userName string) error {
	githubToken := os.Getenv("GITHUB_TOKEN")
	if githubToken == "" {
		return fmt.Errorf("GITHUB_TOKEN not set")
	}

	workflowURL := "https://api.github.com/repos/airbytehq/airbyte-platform-internal/actions/workflows/deploy-branch.yml/dispatches"

	payload := WorkflowDispatch{
		Ref: branch,
		Inputs: map[string]interface{}{
			"namespace":    namespace,
			"branch":       branch,
			"response_url": responseURL,
			"user":         userName,
		},
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest("POST", workflowURL, bytes.NewBuffer(jsonData))
	if err != nil {
		return err
	}

	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("Authorization", "token "+githubToken)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	return nil
}

func handleSlackCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.ParseForm()

	command := SlackCommand{
		Token:       r.FormValue("token"),
		UserName:    r.FormValue("user_name"),
		Text:        r.FormValue("text"),
		ResponseURL: r.FormValue("response_url"),
	}

	// Verify token if configured
	expectedToken := os.Getenv("SLACK_VERIFICATION_TOKEN")
	if expectedToken != "" && command.Token != expectedToken {
		http.Error(w, "Invalid token", http.StatusUnauthorized)
		return
	}

	branch := strings.TrimSpace(command.Text)
	if branch == "" {
		response := SlackResponse{
			ResponseType: "ephemeral",
			Text:         "Please provide a branch name. Usage: `/deploy <branch-name>`",
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		return
	}

	namespace := sanitizeBranchName(branch)

	// Trigger GitHub workflow
	err := triggerGitHubWorkflow(branch, namespace, command.ResponseURL, command.UserName)
	if err != nil {
		response := SlackResponse{
			ResponseType: "ephemeral",
			Text:         fmt.Sprintf("❌ Failed to trigger deployment: %v", err),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		return
	}

	// Send immediate response
	response := SlackResponse{
		ResponseType: "in_channel",
		Text: fmt.Sprintf("🚀 Deployment initiated by @%s\n📌 Branch: `%s`\n📦 Namespace: `%s`\n⏳ GitHub Actions workflow started...\n🔗 Check progress at: https://github.com/airbytehq/airbyte-platform-internal/actions",
			command.UserName, branch, namespace),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func main() {
	log.Println("Starting Slack deploy service (GitHub trigger)...")

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	http.HandleFunc("/slack/deploy", handleSlackCommand)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	log.Printf("Starting HTTP server on port %s", port)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}