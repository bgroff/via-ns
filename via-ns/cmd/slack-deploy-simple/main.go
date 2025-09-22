package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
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
	// Convert to lowercase
	sanitized := strings.ToLower(branch)
	// Replace invalid characters with hyphens
	sanitized = strings.NewReplacer(
		"/", "-",
		"_", "-",
		".", "-",
		" ", "-",
	).Replace(sanitized)
	// Remove any other invalid characters
	var result strings.Builder
	for _, r := range sanitized {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			result.WriteRune(r)
		}
	}
	sanitized = result.String()
	// Remove leading/trailing hyphens
	sanitized = strings.Trim(sanitized, "-")
	// Truncate to 63 characters
	if len(sanitized) > 63 {
		sanitized = sanitized[:63]
	}
	// Ensure it doesn't end with a hyphen after truncation
	sanitized = strings.TrimSuffix(sanitized, "-")
	return sanitized
}

func createDeploymentJob(branch, namespace, responseURL string) error {
	// Create in-cluster config
	config, err := rest.InClusterConfig()
	if err != nil {
		return fmt.Errorf("failed to create k8s config: %v", err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to create k8s client: %v", err)
	}

	// Create the job
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("deploy-%s-%d", namespace, time.Now().Unix()),
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers: []corev1.Container{
						{
							Name:  "deploy",
							Image: "808849570683.dkr.ecr.us-west-2.amazonaws.com/via-deploy-runner:latest",
							Command: []string{"/bin/bash", "-c"},
							Args: []string{fmt.Sprintf(`
								set -e
								export NAMESPACE=%s
								export BRANCH=%s
								export RESPONSE_URL=%s

								# Clone repo
								git clone https://github.com/airbytehq/airbyte-platform-internal.git
								cd airbyte-platform-internal
								git checkout "$BRANCH"

								# Build
								via build --oss

								# Build and publish Docker images
								via docker build --oss --platform linux/amd64 --tag "$NAMESPACE" --publish

								# Create namespace structure
								via-ns create --environment engineering-land --namespace "$NAMESPACE" || true

								# Deploy
								via-ns deploy \
									--environment engineering-land \
									--namespace "$NAMESPACE" \
									--chart oss/charts/v2/airbyte \
									--release airbyte

								# Send success message
								if [ -n "$RESPONSE_URL" ]; then
									curl -X POST "$RESPONSE_URL" \
										-H "Content-Type: application/json" \
										-d "{\"response_type\":\"in_channel\",\"text\":\"✅ Deployment successful!\\n📍 URL: https://${NAMESPACE}.land.dev.internal.airbyte.dev\\n📦 Namespace: ${NAMESPACE}\"}"
								fi
							`, namespace, branch, responseURL)},
							Env: []corev1.EnvVar{
								{Name: "AWS_REGION", Value: "us-west-2"},
								{Name: "DOCKER_REGISTRY", Value: "808849570683.dkr.ecr.us-west-2.amazonaws.com"},
							},
						},
					},
					ServiceAccountName: "deploy-runner",
				},
			},
			BackoffLimit: func(i int32) *int32 { return &i }(1),
		},
	}

	_, err = clientset.BatchV1().Jobs("default").Create(context.Background(), job, metav1.CreateOptions{})
	return err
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

	namespace := sanitizeBranchName(branch)

	// Create deployment job
	err := createDeploymentJob(branch, namespace, command.ResponseURL)
	if err != nil {
		response := SlackResponse{
			ResponseType: "ephemeral",
			Text:         fmt.Sprintf("❌ Failed to start deployment: %v", err),
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
		return
	}

	// Send immediate response
	response := SlackResponse{
		ResponseType: "in_channel",
		Text:         fmt.Sprintf("🚀 Deployment job started by @%s\n📌 Branch: `%s`\n📦 Namespace: `%s`\n⏳ This may take 10-15 minutes...", command.UserName, branch, namespace),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	http.HandleFunc("/slack/deploy", handleSlackCommand)
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("OK"))
	})

	log.Printf("Starting Slack deploy service on port %s", port)
	log.Fatal(http.ListenAndServe(":"+port, nil))
}