package cmd

import (
	"fmt"
	"io/ioutil"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
	"time"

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

var createCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new namespace deployment structure from templates",
	RunE:  runCreate,
}

var airbyteImages = []string{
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

	createCmd.Flags().StringVarP(&environment, "environment", "e", "", "Environment name (required)")
	createCmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Kubernetes namespace (required)")
	createCmd.MarkFlagRequired("environment")
	createCmd.MarkFlagRequired("namespace")

	rootCmd.AddCommand(deployCmd)
	rootCmd.AddCommand(publishCmd)
	rootCmd.AddCommand(createCmd)
}

func Execute() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runDeploy(cmd *cobra.Command, args []string) error {
	valuesDir := fmt.Sprintf("%s/%s", environment, namespace)
	valuesFile := filepath.Join(valuesDir, "values.yaml")

	if _, err := os.Stat(valuesFile); os.IsNotExist(err) {
		return fmt.Errorf("values file not found: %s", valuesFile)
	}

	// Check if namespace exists
	fmt.Printf("Checking namespace: %s\n", namespace)
	checkNsCmd := exec.Command("kubectl", "get", "namespace", namespace)
	checkNsCmd.Stdout = nil
	checkNsCmd.Stderr = nil
	nsExists := checkNsCmd.Run() == nil

	if !nsExists {
		// Create namespace with expiration annotation
		fmt.Printf("Creating namespace: %s\n", namespace)
		expiresAt := time.Now().AddDate(0, 0, 3).Format(time.RFC3339) // 3 days from now

		namespaceYaml := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %s
  annotations:
    airbyte.dev/deploy.expiresAt: "%s"
`, namespace, expiresAt)

		// Apply namespace YAML
		createNsCmd := exec.Command("kubectl", "apply", "-f", "-")
		createNsCmd.Stdin = strings.NewReader(namespaceYaml)
		createNsCmd.Stdout = os.Stdout
		createNsCmd.Stderr = os.Stderr
		if err := createNsCmd.Run(); err != nil {
			return fmt.Errorf("failed to create namespace: %w", err)
		}
		fmt.Printf("Created namespace %s with expiration: %s\n", namespace, expiresAt)
	} else {
		fmt.Printf("Namespace %s already exists, continuing...\n", namespace)
	}

	// Generate files from templates if they don't exist
	if err := generateFilesFromTemplates(namespace, valuesDir); err != nil {
		return fmt.Errorf("failed to generate files from templates: %w", err)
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

func generateFilesFromTemplates(namespace, valuesDir string) error {
	// Create output directory if it doesn't exist
	if err := os.MkdirAll(valuesDir, 0755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}

	// Template files to generate
	templates := []struct {
		templateFile string
		outputFile   string
		description  string
	}{
		{"/templates/ingress.yaml.template", filepath.Join(valuesDir, "ingress.yaml"), "ingress with hostname"},
		{"/templates/values.yaml.template", filepath.Join(valuesDir, "values.yaml"), "values with image tag"},
		{"/templates/enterprise-license.yaml", filepath.Join(valuesDir, "enterprise-license.yaml"), "license secret"},
	}

	// Template data
	data := struct {
		Namespace string
	}{
		Namespace: namespace,
	}

	for _, tmplInfo := range templates {
		// Skip if file already exists
		if _, err := os.Stat(tmplInfo.outputFile); err == nil {
			fmt.Printf("%s already exists, skipping\n", filepath.Base(tmplInfo.outputFile))
			continue
		}

		// For non-template files (like enterprise-license.yaml), just copy
		if !strings.HasSuffix(tmplInfo.templateFile, ".template") {
			content, err := ioutil.ReadFile(tmplInfo.templateFile)
			if err != nil {
				return fmt.Errorf("failed to read %s: %w", tmplInfo.templateFile, err)
			}
			if err := ioutil.WriteFile(tmplInfo.outputFile, content, 0644); err != nil {
				return fmt.Errorf("failed to write %s: %w", tmplInfo.outputFile, err)
			}
			fmt.Printf("Copied %s to %s\n", filepath.Base(tmplInfo.templateFile), tmplInfo.outputFile)
			continue
		}

		// Read template file
		templateContent, err := ioutil.ReadFile(tmplInfo.templateFile)
		if err != nil {
			return fmt.Errorf("failed to read template %s: %w", tmplInfo.templateFile, err)
		}

		// Parse and execute template
		tmpl, err := template.New(filepath.Base(tmplInfo.templateFile)).Parse(string(templateContent))
		if err != nil {
			return fmt.Errorf("failed to parse template %s: %w", tmplInfo.templateFile, err)
		}

		// Create output file
		outputFile, err := os.Create(tmplInfo.outputFile)
		if err != nil {
			return fmt.Errorf("failed to create %s: %w", tmplInfo.outputFile, err)
		}

		// Execute template
		if err := tmpl.Execute(outputFile, data); err != nil {
			outputFile.Close()
			return fmt.Errorf("failed to execute template %s: %w", tmplInfo.templateFile, err)
		}
		outputFile.Close()

		fmt.Printf("Generated %s (%s: %s)\n", filepath.Base(tmplInfo.outputFile), tmplInfo.description, namespace)
	}

	return nil
}

func runCreate(cmd *cobra.Command, args []string) error {
	valuesDir := fmt.Sprintf("%s/%s", environment, namespace)

	// Check if directory already exists
	if _, err := os.Stat(valuesDir); err == nil {
		return fmt.Errorf("directory %s already exists", valuesDir)
	}

	fmt.Printf("Creating deployment structure for environment=%s, namespace=%s\n", environment, namespace)

	// Generate all files from templates
	if err := generateFilesFromTemplates(namespace, valuesDir); err != nil {
		return fmt.Errorf("failed to generate files from templates: %w", err)
	}

	fmt.Printf("\nSuccessfully created deployment structure at %s\n", valuesDir)
	fmt.Printf("Files created:\n")
	fmt.Printf("  - ingress.yaml (hostname: %s.dev.land.internal.airbyte.dev)\n", namespace)
	fmt.Printf("  - values.yaml (image tag: %s)\n", namespace)
	fmt.Printf("  - enterprise-license.yaml\n")
	fmt.Printf("\nYou can now deploy using:\n")
	fmt.Printf("  via-ns deploy -e %s -n %s -c <chart-path> -r <release-name>\n", environment, namespace)

	return nil
}