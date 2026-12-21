#!/bin/sh
# Runner job-started hook: wait for a running cache prune before any step resolves a cached tool.
exec /usr/local/bin/fleet-ci-go-cache job-started
