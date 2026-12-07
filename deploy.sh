#!/bin/bash
# Build paste, push it to ECR, and run that version on the server.
#
#   ./deploy.sh
#
# The image is tagged with the git commit, so only committed code is deployed.
# To roll back, check out an older commit and run ./deploy.sh again.
set -euo pipefail

REGION=eu-west-2
REGISTRY=700629874624.dkr.ecr.$REGION.amazonaws.com
IMAGE=$REGISTRY/paste
HOST=${DEPLOY_HOST:-lfs3}

cd "$(dirname "$0")"

if [ -n "$(git status --porcelain)" ]; then
    echo "Uncommitted changes. Commit them first, so the image matches a commit." >&2
    exit 1
fi
TAG=$(git rev-parse --short=12 HEAD)

echo "==> Building $IMAGE:$TAG"
# --network host: builds only need plain internet access for pip.
docker build --pull --network host -t "$IMAGE:$TAG" .

echo "==> Pushing to ECR"
aws ecr get-login-password --region "$REGION" \
    | docker login --username AWS --password-stdin "$REGISTRY"
docker push "$IMAGE:$TAG"

echo "==> Starting $TAG on $HOST"
ssh "$HOST" "set -e
    cd /srv/hosting
    if grep -q '^PASTE_TAG=' .env; then
        sed -i 's/^PASTE_TAG=.*/PASTE_TAG=$TAG/' .env
    else
        echo 'PASTE_TAG=$TAG' >> .env
    fi
    docker compose pull paste
    docker compose up -d paste"

echo "==> Deployed paste $TAG"
