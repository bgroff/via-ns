#!/bin/bash

set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# Configuration
ENVIRONMENT="engineering-land"
CHART_PATH="oss/charts/v2/airbyte"
RELEASE_NAME="airbyte"
REPO_URL="https://github.com/airbytehq/airbyte-platform-internal.git"
ECR_REGISTRY="808849570683.dkr.ecr.us-west-2.amazonaws.com"

# Function to print colored output
print_status() {
    echo -e "${GREEN}[$(date +'%Y-%m-%d %H:%M:%S')]${NC} $1"
}

print_error() {
    echo -e "${RED}[$(date +'%Y-%m-%d %H:%M:%S')] ERROR:${NC} $1"
}

print_warning() {
    echo -e "${YELLOW}[$(date +'%Y-%m-%d %H:%M:%S')] WARNING:${NC} $1"
}

# Function to sanitize branch name for use as namespace
sanitize_branch_name() {
    local branch=$1
    # Convert to lowercase
    local sanitized=$(echo "$branch" | tr '[:upper:]' '[:lower:]')
    # Replace invalid characters with hyphens
    sanitized=$(echo "$sanitized" | sed 's/[^a-z0-9-]/-/g')
    # Remove leading/trailing hyphens
    sanitized=$(echo "$sanitized" | sed 's/^-//;s/-$//')
    # Truncate to 63 characters (k8s namespace limit)
    sanitized=${sanitized:0:63}
    # Ensure it doesn't end with a hyphen after truncation
    sanitized=$(echo "$sanitized" | sed 's/-$//')
    echo "$sanitized"
}

# Check for required arguments
if [ $# -eq 0 ]; then
    echo "Usage: $0 <branch-name> [workspace-dir]"
    echo "Example: $0 feature/my-awesome-feature /tmp/airbyte-builds"
    exit 1
fi

BRANCH=$1
WORKSPACE=${2:-"/tmp/airbyte-deploy-$(date +%s)"}
NAMESPACE=$(sanitize_branch_name "$BRANCH")

print_status "Starting deployment for branch: $BRANCH"
print_status "Using namespace: $NAMESPACE"
print_status "Workspace: $WORKSPACE"

# Step 1: Clone the repository and checkout branch
print_status "Cloning repository and checking out branch..."
mkdir -p "$WORKSPACE"
cd "$WORKSPACE"

if [ ! -d "airbyte-platform-internal" ]; then
    git clone "$REPO_URL"
fi

cd airbyte-platform-internal
git fetch origin
git checkout "$BRANCH"
git pull origin "$BRANCH"

print_status "Checked out branch: $(git rev-parse --abbrev-ref HEAD)"

# Step 2: Build the code using via
print_status "Building Airbyte..."
via build --oss

# Step 3: Generate docker images using via
print_status "Building Docker images..."
# Build all OSS images for linux/amd64
via docker build --oss --platform linux/amd64 --tag "$NAMESPACE"

# Step 4: Login to ECR
print_status "Logging into ECR..."
aws ecr get-login-password --region us-west-2 | docker login --username AWS --password-stdin "$ECR_REGISTRY"

# Step 5: Tag and push images to ECR
print_status "Pushing images to ECR..."
# Use via-ns publish command to push all images
cd "$WORKSPACE"
via-ns publish --tag "$NAMESPACE" --branch "$NAMESPACE" --platform linux/amd64

# Step 6: Create namespace structure if needed
print_status "Creating deployment structure..."
via-ns create --environment "$ENVIRONMENT" --namespace "$NAMESPACE" || print_warning "Deployment structure already exists"

# Step 7: Deploy using Helm
print_status "Deploying to Kubernetes..."
cd "$WORKSPACE/airbyte-platform-internal"
via-ns deploy \
    --environment "$ENVIRONMENT" \
    --namespace "$NAMESPACE" \
    --chart "$CHART_PATH" \
    --release "$RELEASE_NAME"

# Step 8: Get the deployment URL
DEPLOYMENT_URL="https://${NAMESPACE}.land.dev.internal.airbyte.dev"
print_status "Deployment complete!"
print_status "URL: $DEPLOYMENT_URL"
print_status "Namespace: $NAMESPACE"
print_status "Expires: $(date -d '+3 days' '+%Y-%m-%d %H:%M:%S')"

# Output for CI/CD integration
echo "::set-output name=namespace::$NAMESPACE"
echo "::set-output name=url::$DEPLOYMENT_URL"