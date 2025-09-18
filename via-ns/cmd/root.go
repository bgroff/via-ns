package cmd

import (
	"fmt"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

var (
	environment string
	namespace   string
	chartPath   string
	releaseName string
	tag         string
	branch      string
	platform    string
)

var rootCmd = &cobra.Command{
	Use:   "via-ns",
	Short: "Deploy Helm charts with namespace-scoped configurations",
	Long:  "via-ns manages Helm deployments using values files organized by environment and namespace",
}

var deployCmd = &cobra.Command{
	Use:   "deploy",
	Short: "Deploy a Helm chart with environment and namespace specific values",
	RunE:  runDeploy,
}

var publishCmd = &cobra.Command{
	Use:   "publish",
	Short: "Publish Airbyte Docker images",
	RunE:  runPublish,
}

var airbyteImages = []string{
	"airbyte/bootloader",
	"airbyte/connector-builder-server",
	"airbyte/connector-sidecar",
	"airbyte/container-orchestrator",
	"airbyte/cron",
	"airbyte/server",
	"airbyte/worker",
	"airbyte/workload-api-server",
	"airbyte/workload-init-container",
	"airbyte/workload-launcher",
}

func init() {
	deployCmd.Flags().StringVarP(&environment, "environment", "e", "", "Environment name (required)")
	deployCmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Kubernetes namespace (required)")
	deployCmd.Flags().StringVarP(&chartPath, "chart", "c", "", "Path to Helm chart (required)")
	deployCmd.Flags().StringVarP(&releaseName, "release", "r", "", "Helm release name (required)")

	deployCmd.MarkFlagRequired("environment")
	deployCmd.MarkFlagRequired("namespace")
	deployCmd.MarkFlagRequired("chart")
	deployCmd.MarkFlagRequired("release")

	publishCmd.Flags().StringVarP(&tag, "tag", "t", "", "Source image tag (required)")
	publishCmd.Flags().StringVarP(&branch, "branch", "b", "", "Branch name to append to ECR tag (required)")
	publishCmd.Flags().StringVarP(&platform, "platform", "p", "all", "Platform to push (linux/amd64, linux/arm64, or all)")
	publishCmd.MarkFlagRequired("tag")
	publishCmd.MarkFlagRequired("branch")

	rootCmd.AddCommand(deployCmd)
	rootCmd.AddCommand(publishCmd)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runDeploy(cmd *cobra.Command, args []string) error {
	valuesDir := filepath.Join("..", fmt.Sprintf("%s/%s", environment, namespace))
	valuesFile := filepath.Join(valuesDir, "values.yaml")

	if _, err := os.Stat(valuesFile); os.IsNotExist(err) {
		return fmt.Errorf("values file not found: %s", valuesFile)
	}

	// Create namespace
	fmt.Printf("Creating namespace: %s\n", namespace)
	createNsCmd := exec.Command("kubectl", "create", "namespace", namespace)
	createNsCmd.Stdout = os.Stdout
	createNsCmd.Stderr = os.Stderr
	if err := createNsCmd.Run(); err != nil {
		// Namespace might already exist, check if that's the case
		checkNsCmd := exec.Command("kubectl", "get", "namespace", namespace)
		if checkErr := checkNsCmd.Run(); checkErr != nil {
			return fmt.Errorf("failed to create namespace: %w", err)
		}
		fmt.Printf("Namespace %s already exists\n", namespace)
	}

	// Apply all manifests in the namespace directory (except values.yaml)
	if _, err := os.Stat(valuesDir); err == nil {
		files, err := ioutil.ReadDir(valuesDir)
		if err != nil {
			return fmt.Errorf("failed to read directory: %w", err)
		}

		for _, file := range files {
			if file.IsDir() {
				continue
			}

			filename := file.Name()
			// Skip values.yaml and non-yaml files
			if filename == "values.yaml" || (!strings.HasSuffix(filename, ".yaml") && !strings.HasSuffix(filename, ".yml")) {
				continue
			}

			manifestPath := filepath.Join(valuesDir, filename)
			fmt.Printf("Applying manifest: %s\n", manifestPath)
			applyCmd := exec.Command("kubectl", "apply", "-f", manifestPath, "-n", namespace)
			applyCmd.Stdout = os.Stdout
			applyCmd.Stderr = os.Stderr
			if err := applyCmd.Run(); err != nil {
				return fmt.Errorf("failed to apply manifest %s: %w", filename, err)
			}
		}
	}

	// Run helm upgrade with install flag
	helmArgs := []string{
		"upgrade",
		"--install",
		releaseName,
		chartPath,
		"--namespace", namespace,
		"--values", valuesFile,
		"--set", fmt.Sprintf("global.image.tag=%s", namespace),
		"--set", "global.image.registry=808849570683.dkr.ecr.us-west-2.amazonaws.com",
	}

	fmt.Printf("Running: helm %v\n", helmArgs)

	helmCmd := exec.Command("helm", helmArgs...)
	helmCmd.Stdout = os.Stdout
	helmCmd.Stderr = os.Stderr
	helmCmd.Stdin = os.Stdin

	if err := helmCmd.Run(); err != nil {
		return fmt.Errorf("helm install failed: %w", err)
	}

	fmt.Printf("Successfully deployed %s to namespace %s\n", releaseName, namespace)
	return nil
}

func runPublish(cmd *cobra.Command, args []string) error {
	ecrRegistry := "808849570683.dkr.ecr.us-west-2.amazonaws.com"
	ecrTag := branch

	var platforms []string
	switch platform {
	case "all":
		platforms = []string{"linux/amd64", "linux/arm64"}
	case "linux/amd64", "linux/arm64":
		platforms = []string{platform}
	default:
		return fmt.Errorf("invalid platform: %s (use linux/amd64, linux/arm64, or all)", platform)
	}

	fmt.Printf("Publishing Airbyte images with tag %s to ECR with tag %s for platforms: %v\n", tag, ecrTag, platforms)

	// Use buildx for multi-platform support
	if len(platforms) > 1 {
		// Create a new buildx builder if pushing multiple platforms
		fmt.Println("Setting up docker buildx for multi-platform push...")
		createBuilderCmd := exec.Command("docker", "buildx", "create", "--use", "--name", "multiplatform-builder")
		createBuilderCmd.Stdout = os.Stdout
		createBuilderCmd.Stderr = os.Stderr
		createBuilderCmd.Run() // Ignore error if builder already exists
	}

	for _, image := range airbyteImages {
		sourceImage := fmt.Sprintf("%s:%s", image, tag)
		targetImage := fmt.Sprintf("%s/%s:%s", ecrRegistry, image, ecrTag)

		fmt.Printf("\nProcessing %s for platforms: %v\n", image, platforms)

		if len(platforms) == 1 {
			// Single platform - use local image, no pull
			fmt.Printf("Tagging local image %s as %s\n", sourceImage, targetImage)
			tagCmd := exec.Command("docker", "tag", sourceImage, targetImage)
			tagCmd.Stdout = os.Stdout
			tagCmd.Stderr = os.Stderr
			if err := tagCmd.Run(); err != nil {
				return fmt.Errorf("failed to tag image %s: %w", sourceImage, err)
			}

			fmt.Printf("Pushing %s\n", targetImage)
			pushCmd := exec.Command("docker", "push", targetImage)
			pushCmd.Stdout = os.Stdout
			pushCmd.Stderr = os.Stderr
			if err := pushCmd.Run(); err != nil {
				return fmt.Errorf("failed to push image %s: %w", targetImage, err)
			}
		} else {
			// Multiple platforms - use local images, no pull
			fmt.Printf("Creating and pushing multi-platform manifest for %s\n", targetImage)

			// Use buildx imagetools to create and push multi-platform image
			buildxArgs := []string{"buildx", "imagetools", "create", "-t", targetImage}
			for range platforms {
				buildxArgs = append(buildxArgs, fmt.Sprintf("%s", sourceImage))
			}

			buildxCmd := exec.Command("docker", buildxArgs...)
			buildxCmd.Stdout = os.Stdout
			buildxCmd.Stderr = os.Stderr
			if err := buildxCmd.Run(); err != nil {
				// Fallback to pushing each platform separately
				fmt.Printf("Buildx failed, falling back to individual platform pushes\n")
				for _, plat := range platforms {
					platformTag := fmt.Sprintf("%s-%s", ecrTag, strings.ReplaceAll(strings.ReplaceAll(plat, "/", "-"), "linux-", ""))
					platformTarget := fmt.Sprintf("%s/%s:%s", ecrRegistry, image, platformTag)

					fmt.Printf("Tagging and pushing local %s for %s\n", sourceImage, plat)
					tagCmd := exec.Command("docker", "tag", sourceImage, platformTarget)
					tagCmd.Run()

					pushCmd := exec.Command("docker", "push", platformTarget)
					pushCmd.Stdout = os.Stdout
					pushCmd.Stderr = os.Stderr
					if err := pushCmd.Run(); err != nil {
						fmt.Printf("Warning: failed to push %s: %v\n", platformTarget, err)
					}
				}
			}
		}
	}

	fmt.Println("\nSuccessfully published all images to ECR")
	return nil
}