package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

type SlackCommand struct {
	Token       string `json:"token"`
	TeamID      string `json:"team_id"`
	TeamDomain  string `json:"team_domain"`
	ChannelID   string `json:"channel_id"`
	ChannelName string `json:"channel_name"`
	UserID      string `json:"user_id"`
	UserName    string `json:"user_name"`
	Command     string `json:"command"`
	Text        string `json:"text"`
	ResponseURL string `json:"response_url"`
}

type SlackResponse struct {
	ResponseType string `json:"response_type"`
	Text         string `json:"text"`
}

func sanitizeBranchName(branch string) string {
	// Kubernetes namespace requirements:
	// - Max 63 characters
	// - Lowercase alphanumeric and hyphens only
	// - Must start and end with alphanumeric

	// Convert to lowercase
	sanitized := strings.ToLower(branch)

	// Replace common separators with hyphens
	sanitized = strings.NewReplacer(
		"/", "-",    // feature/foo -> feature-foo
		"_", "-",    // feature_foo -> feature-foo
		".", "-",    // v1.2.3 -> v1-2-3
		" ", "-",    // any spaces -> hyphens
		"@", "-at-", // user@foo -> user-at-foo
		"+", "-plus-", // foo+bar -> foo-plus-bar
	).Replace(sanitized)

	// Remove any other invalid characters (keep only lowercase, numbers, hyphens)
	var result strings.Builder
	for _, r := range sanitized {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result.WriteRune(r)
		}
	}
	sanitized = result.String()

	// Remove consecutive hyphens
	for strings.Contains(sanitized, "--") {
		sanitized = strings.ReplaceAll(sanitized, "--", "-")
	}

	// Remove leading/trailing hyphens
	sanitized = strings.Trim(sanitized, "-")

	// Truncate to 63 characters (Kubernetes limit)
	if len(sanitized) > 63 {
		sanitized = sanitized[:63]
	}

	// Ensure it doesn't end with a hyphen after truncation
	sanitized = strings.TrimSuffix(sanitized, "-")

	// If empty or starts with number, prefix with "br-"
	if sanitized == "" {
		sanitized = "default"
	} else if sanitized[0] >= '0' && sanitized[0] <= '9' {
		sanitized = "br-" + sanitized
		if len(sanitized) > 63 {
			sanitized = sanitized[:63]
		}
	}

	return sanitized
}

func deployBranch(branch string, responseURL string) {
	namespace := sanitizeBranchName(branch)
	environment := "engineering-land"

	// Send initial response
	sendSlackResponse(responseURL, fmt.Sprintf("🚀 Deploying branch `%s` as namespace `%s`... This will take a few minutes.", branch, namespace))

	// Step 1: Clone and checkout
	log.Printf("Creating workspace directory...")
	workspace := fmt.Sprintf("/tmp/airbyte-deploy-%d", time.Now().Unix())
	os.MkdirAll(workspace, 0755)

	// Clone repo with GitHub token authentication
	log.Printf("Getting GitHub token...")
	githubToken := os.Getenv("GITHUB_TOKEN")
	if githubToken == "" {
		log.Printf("ERROR: GITHUB_TOKEN not configured")
		sendSlackResponse(responseURL, "❌ Deployment failed: GITHUB_TOKEN not configured")
		return
	}

	log.Printf("Cloning repository...")
	repoURL := fmt.Sprintf("https://%s@github.com/airbytehq/airbyte-platform-internal.git", githubToken)
	cloneCmd := exec.Command("git", "clone", repoURL)
	cloneCmd.Dir = workspace
	if err := cloneCmd.Run(); err != nil {
		log.Printf("ERROR: Failed to clone repository: %v", err)
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Failed to clone repository: %v", err))
		return
	}

	repoDir := fmt.Sprintf("%s/airbyte-platform-internal", workspace)

	// Checkout branch
	log.Printf("Checking out branch: %s", branch)
	checkoutCmd := exec.Command("git", "checkout", branch)
	checkoutCmd.Dir = repoDir
	if err := checkoutCmd.Run(); err != nil {
		log.Printf("ERROR: Failed to checkout branch: %v", err)
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Failed to checkout branch: %v", err))
		return
	}

	// Configure via to know about the platform repo path
	log.Printf("Configuring via with repo path...")
	configCmd := exec.Command("via", "config", "set", "-k", "platform_repo_path", "-v", repoDir)
	configOutput, configErr := configCmd.CombinedOutput()
	if configErr != nil {
		log.Printf("ERROR: Failed to configure via: %v\nOutput: %s", configErr, string(configOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Failed to configure via: %s", string(configOutput)))
		return
	}

	// Step 2: Build
	log.Printf("Building Airbyte OSS...")
	buildCmd := exec.Command("via", "build", "oss")
	buildCmd.Dir = repoDir
	buildCmd.Env = append(os.Environ(),
		"DOCKER_HOST="+os.Getenv("DOCKER_HOST"),
		"_EXPERIMENTAL_DAGGER_RUNNER_HOST=docker-container://dagger-engine",
	)
	buildOutput, err := buildCmd.CombinedOutput()
	if err != nil {
		log.Printf("ERROR: Build failed: %v\nOutput: %s", err, string(buildOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Build failed: %s", string(buildOutput)))
		return
	}
	log.Printf("Build completed successfully")

	// Step 3: Build Docker images
	log.Printf("Building Docker images with tag: %s", namespace)
	cmdArgs := []string{"docker", "build", "--oss", "--platform", "linux/amd64", "--tag", namespace}
	dockerCmd := exec.Command("via", cmdArgs...)
	dockerCmd.Dir = repoDir
	dockerCmd.Env = append(os.Environ(),
		"DOCKER_HOST="+os.Getenv("DOCKER_HOST"),
		"_EXPERIMENTAL_DAGGER_RUNNER_HOST=docker-container://dagger-engine",
	)
	dockerOutput, err := dockerCmd.CombinedOutput()
	if err != nil {
		log.Printf("ERROR: Docker build failed: %v\nOutput: %s", err, string(dockerOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Docker build failed: %s", string(dockerOutput)))
		return
	}
	log.Printf("Docker build completed successfully")

	// Re-tag images to expected namespace format
	log.Printf("Re-tagging images to namespace format...")
	airbyteImages := []string{
		"airbyte/bootloader",
		"airbyte/connector-builder-server",
		"airbyte/connector-sidecar",
		"airbyte/container-orchestrator",
		"airbyte/cron",
		"airbyte/db",
		"airbyte/server",
		"airbyte/worker",
		"airbyte/workload-api-server",
		"airbyte/workload-init-container",
		"airbyte/workload-launcher",
	}

	for _, img := range airbyteImages {
		for _, sourceTag := range []string{"dev", "latest", namespace} {
			sourceImg := fmt.Sprintf("%s:%s", img, sourceTag)
			targetImg := fmt.Sprintf("%s:%s", img, namespace)

			checkCmd := exec.Command("docker", "image", "inspect", sourceImg)
			checkCmd.Env = append(os.Environ(), "DOCKER_HOST="+os.Getenv("DOCKER_HOST"))
			if checkCmd.Run() == nil {
				retagCmd := exec.Command("docker", "tag", sourceImg, targetImg)
				retagCmd.Env = append(os.Environ(), "DOCKER_HOST="+os.Getenv("DOCKER_HOST"))
				retagCmd.Run()
				break
			}
		}
	}

	// Step 4: Push to ECR
	log.Printf("Logging into ECR...")
	loginCmd := exec.Command("sh", "-c", "aws ecr get-login-password --region us-west-2 | docker login --username AWS --password-stdin 808849570683.dkr.ecr.us-west-2.amazonaws.com")
	if err := loginCmd.Run(); err != nil {
		log.Printf("ERROR: ECR login failed: %v", err)
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: ECR login failed: %v", err))
		return
	}

	log.Printf("Publishing images to ECR...")
	publishCmd := exec.Command("via-ns", "publish", "--tag", namespace, "--branch", namespace, "--platform", "linux/amd64")
	publishOutput, err := publishCmd.CombinedOutput()
	if err != nil {
		log.Printf("ERROR: Image push failed: %v\nOutput: %s", err, string(publishOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Image push failed: %s", string(publishOutput)))
		return
	}
	log.Printf("Images published successfully")

	// Step 5: Create namespace structure
	log.Printf("Creating namespace structure...")
	createCmd := exec.Command("via-ns", "create", "--environment", environment, "--namespace", namespace)
	createCmd.Dir = repoDir
	createOutput, createErr := createCmd.CombinedOutput()
	if createErr != nil {
		log.Printf("ERROR: Create structure failed: %v\nOutput: %s", createErr, string(createOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: Create structure failed: %s", string(createOutput)))
		return
	}
	log.Printf("Create structure output: %s", string(createOutput))

	// Step 6: Deploy with Helm
	log.Printf("Deploying with Helm...")
	chartPath := fmt.Sprintf("%s/oss/charts/v2/airbyte", repoDir)
	deployArgs := []string{
		"deploy",
		"--environment", environment,
		"--namespace", namespace,
		"--chart", chartPath,
		"--release", "airbyte",
	}

	deployCmd := exec.Command("via-ns", deployArgs...)
	deployCmd.Dir = repoDir
	deployOutput, deployErr := deployCmd.CombinedOutput()
	if deployErr != nil {
		log.Printf("ERROR: Deployment failed: %v\nOutput: %s", deployErr, string(deployOutput))
		sendSlackResponse(responseURL, fmt.Sprintf("❌ Deployment failed: %s", string(deployOutput)))
		return
	}
	log.Printf("Deploy output: %s", string(deployOutput))

	log.Printf("Deployment completed successfully!")

	// Success!
	url := fmt.Sprintf("https://%s.dev.land.internal.airbyte.dev", namespace)
	expiresAt := time.Now().Add(72 * time.Hour).Format(time.RFC3339)

	successMsg := fmt.Sprintf("✅ Deployment successful!\n"+
		"📍 URL: %s\n"+
		"📦 Namespace: `%s`\n"+
		"⏰ Expires: %s\n"+
		"🔄 To redeploy, use: `/deploy %s`",
		url, namespace, expiresAt, branch)

	sendSlackResponse(responseURL, successMsg)
}

func sendSlackResponse(responseURL, message string) {
	if responseURL == "" {
		log.Printf("No response URL provided, skipping Slack message: %s", message)
		return
	}

	response := SlackResponse{
		ResponseType: "in_channel",
		Text:         message,
	}

	jsonData, err := json.Marshal(response)
	if err != nil {
		log.Printf("Failed to marshal Slack response: %v", err)
		return
	}

	log.Printf("Sending to Slack: %s", message)
	resp, err := http.Post(responseURL, "application/json", strings.NewReader(string(jsonData)))
	if err != nil {
		log.Printf("Failed to send Slack response: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("Slack response returned status %d", resp.StatusCode)
	} else {
		log.Printf("Successfully sent message to Slack")
	}
}

func handleSlackCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse form data
	r.ParseForm()

	command := SlackCommand{
		Token:       r.FormValue("token"),
		TeamID:      r.FormValue("team_id"),
		TeamDomain:  r.FormValue("team_domain"),
		ChannelID:   r.FormValue("channel_id"),
		ChannelName: r.FormValue("channel_name"),
		UserID:      r.FormValue("user_id"),
		UserName:    r.FormValue("user_name"),
		Command:     r.FormValue("command"),
		Text:        r.FormValue("text"),
		ResponseURL: r.FormValue("response_url"),
	}

	// Verify token if configured
	expectedToken := os.Getenv("SLACK_VERIFICATION_TOKEN")
	if expectedToken != "" && command.Token != expectedToken {
		http.Error(w, "Invalid token", http.StatusUnauthorized)
		return
	}

	// Extract branch name from command text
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

	// Send immediate response
	response := SlackResponse{
		ResponseType: "in_channel",
		Text:         fmt.Sprintf("🚀 Deployment initiated by @%s for branch: `%s`", command.UserName, branch),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)

	// Start deployment in background
	go deployBranch(branch, command.ResponseURL)
}

func main() {
	log.Println("Starting slack-deploy service...")

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// Test that required commands are available
	requiredCmds := []string{"git", "docker", "kubectl", "helm", "aws", "via", "via-ns"}
	for _, cmd := range requiredCmds {
		if _, err := exec.LookPath(cmd); err != nil {
			log.Printf("Warning: %s not found in PATH: %v", cmd, err)
		} else {
			log.Printf("✓ Found %s", cmd)
		}
	}

	// Check Docker connection
	if dockerHost := os.Getenv("DOCKER_HOST"); dockerHost != "" {
		log.Printf("Using DOCKER_HOST: %s", dockerHost)
	}

	http.HandleFunc("/slack/deploy", handleSlackCommand)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	log.Printf("Starting HTTP server on port %s", port)
	server := &http.Server{
		Addr:         ":" + port,
		Handler:      nil,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}

	if err := server.ListenAndServe(); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}