-- From here on a run starts a real sandbox. What was asked for while the launcher was a fake one
-- must not: it ends now.
UPDATE executions SET status = 'failed', reason = 'fake_launcher', finished_at = now() WHERE status = 'running';
UPDATE runs SET status = 'failed', reason = 'fake_launcher', finished_at = now() WHERE status IN ('queued', 'running');
DROP TABLE IF EXISTS fake_jobs;
