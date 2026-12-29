//go:build linux

// Command stub stands for the sandbox image in make kube-check. It has no model: the request
// says what to do. It also checks that it runs as locked down as it should.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/kruzer-platform/kruzer-agent-runtime/internal/contract"
)

func main() {
	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	if err := run(stop); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func run(stop context.Context) error {
	f, err := os.Open(filepath.Join(contract.Dir, contract.TaskFile))
	if err != nil {
		return err
	}
	task, err := contract.ReadTask(f)
	if err != nil {
		return err
	}
	token, err := os.ReadFile(filepath.Join(contract.Dir, contract.ResultTokenFile))
	if err != nil {
		return err
	}
	send := func(url, contentType string, body []byte) error {
		for { // until the runtime answers: it may be restarting
			req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+string(token))
			req.Header.Set("Content-Type", contentType)
			res, err := http.DefaultClient.Do(req) // #nosec G704 -- the task's own URL
			if err == nil {
				_ = res.Body.Close()
				if res.StatusCode == http.StatusNoContent {
					return nil
				}
				if res.StatusCode < 500 {
					return errors.New(res.Status)
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
	}

	status, reason := contract.StatusFailed, &contract.Reason{Code: contract.ReasonHarness, Message: "locked down as it should"}
	if err := checkPod(); err != nil {
		reason = &contract.Reason{Code: contract.ReasonInvalidTask, Message: err.Error()}
	}
	switch mode := task.Untrusted[0].Content; mode {
	case "exit":
		return errors.New("told to fail")
	case "fill":
		disk, err := os.Create("/work/big")
		if err != nil {
			return err
		}
		if err := syscall.Fallocate(int(disk.Fd()), 0, 0, 4300<<20); err != nil { // over the 4 GiB of its limit
			return err
		}
		<-stop.Done()
	case "wait", "wait-once":
		if mode == "wait-once" && task.Execution > 1 {
			break
		}
		select {
		case <-stop.Done():
		case <-time.After(20 * time.Second):
			if mode == "wait-once" {
				<-stop.Done()
			}
		}
	}
	if err := send(task.TranscriptURL, contract.TranscriptContentType, []byte("{}\n")); err != nil {
		return err
	}
	if stop.Err() != nil {
		return errors.New("told to stop: no result")
	}
	body, err := contract.Result{ContractVersion: contract.Version, RunID: task.RunID, Execution: task.Execution,
		Status: status, Summary: "done", Reason: reason}.Encode()
	if err != nil {
		return err
	}
	return send(task.ResultURL, contract.ResultContentType, body)
}

func checkPod() error {
	if uid := os.Getuid(); uid != 65532 {
		return fmt.Errorf("runs as %d", uid)
	}
	if _, err := os.Stat("/var/run/secrets/kubernetes.io"); err == nil {
		return errors.New("it has a token of Kubernetes")
	}
	if err := os.WriteFile("/x", nil, 0o600); err == nil {
		return errors.New("the root filesystem can be written")
	}
	for _, dir := range []string{"/work", "/home/agent", "/tmp"} {
		if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o600); err != nil {
			return err
		}
	}
	for _, name := range []string{contract.EnvLLMURL, contract.EnvLLMKey, contract.EnvMCPURL, contract.EnvMCPToken} {
		if os.Getenv(name) == "" {
			return fmt.Errorf("%s is empty", name)
		}
	}
	return nil
}
