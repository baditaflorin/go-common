// Package croncheckpoint provides a shared, restart-safe checkpoint library for
// fleet cron jobs. It matches DomainScope's capture_job_checkpoint Postgres
// schema (477_capture_job_checkpoint.sql) and offers a batched runner with
// atomic per-batch checkpoint commits, graceful SIGINT/SIGTERM drain, zero-redo
// resume, and clean exit when work is complete.
package croncheckpoint
