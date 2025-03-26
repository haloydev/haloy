#!/bin/bash
cd $(git rev-parse --show-toplevel)
docker build -t turkis-manager-dev -f ./dev/manager/Dockerfile.dev .
