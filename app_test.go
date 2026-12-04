package main

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/kneu-messenger-pigeon/client-framework/models"
	"github.com/stretchr/testify/assert"
	tele "gopkg.in/telebot.v4"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

type syncBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()
	return b.buffer.String()
}

func TestRunApp(t *testing.T) {
	setTestEnvVars := func() {
		loadTestBaseConfigVars()
		_ = os.Setenv("TELEGRAM_TOKEN", "test-token")
		_ = os.Setenv("TELEGRAM_OFFLINE", "1")
	}

	t.Run("Run with mock config", func(t *testing.T) {
		setTestEnvVars()

		// the app writes to out from many goroutines
		var out syncBuffer

		runAppDone := make(chan struct{})
		go func() {
			// the controller reports the start after Executor has subscribed to SIGINT,
			// so the signal stops the app instead of killing the test binary
			for !strings.Contains(out.String(), TelegramControllerStartedMessage) {
				select {
				case <-runAppDone: // runApp has failed before the start: nothing to stop
					return
				case <-time.After(time.Millisecond * 10):
				}
			}
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)
		}()

		err := runApp(&out)
		close(runAppDone)

		// runApp returns after Executor has waited for all of its goroutines, so the output is complete
		outputString := out.String()
		fmt.Println(outputString)

		assert.NoError(t, err)
		assert.Contains(t, outputString, TelegramControllerStartedMessage)
		assert.Contains(t, outputString, "Started consuming ")
	})

	t.Run("Run with wrong env file", func(t *testing.T) {
		previousWd, err := os.Getwd()
		assert.NoErrorf(t, err, "Failed to get working dir: %s", err)
		tmpDir := os.TempDir() + "/telegram-app-run-dir"
		tmpEnvFilepath := tmpDir + "/.env"

		defer func() {
			_ = os.Chdir(previousWd)
			_ = os.Remove(tmpEnvFilepath)
			_ = os.Remove(tmpDir)
		}()

		if _, err := os.Stat(tmpDir); errors.Is(err, os.ErrNotExist) {
			err := os.Mkdir(tmpDir, os.ModePerm)
			assert.NoErrorf(t, err, "Failed to create tmp dir %s: %s", tmpDir, err)
		}
		if _, err := os.Stat(tmpEnvFilepath); errors.Is(err, os.ErrNotExist) {
			err := os.Mkdir(tmpEnvFilepath, os.ModePerm)
			assert.NoErrorf(t, err, "Failed to create tmp  %s/.env: %s", tmpDir, err)
		}

		err = os.Chdir(tmpDir)
		assert.NoErrorf(t, err, "Failed to change working dir: %s", err)

		var out bytes.Buffer
		err = runApp(&out)
		assert.Error(t, err, "Expected for error")
		assert.Containsf(
			t, err.Error(), "Error loading .env file",
			"Expected for Load config error, got: %s", err,
		)
	})

	t.Run("Run with wrong redis driver", func(t *testing.T) {
		_ = os.Setenv("REDIS_DSN", "//")
		defer os.Unsetenv("REDIS_DSN")

		var out bytes.Buffer
		err := runApp(&out)

		expectedError := errors.New("redis: invalid URL scheme: ")

		assert.Error(t, err, "Expected for error")
		assert.Equal(t, expectedError, err, "Expected for another error, got %s", err)
	})
}

func TestHandleExitError(t *testing.T) {
	t.Run("Handle exit error", func(t *testing.T) {
		var actualExitCode int
		var out bytes.Buffer

		testCases := map[error]int{
			errors.New("dummy error"): ExitCodeMainError,
			nil:                       0,
		}

		for err, expectedCode := range testCases {
			out.Reset()
			actualExitCode = handleExitError(&out, err)

			assert.Equalf(
				t, expectedCode, actualExitCode,
				"Expect handleExitError(%v) = %d, actual: %d",
				err, expectedCode, actualExitCode,
			)
			if err == nil {
				assert.Empty(t, out.String(), "Error is not empty")
			} else {
				assert.Contains(t, out.String(), err.Error(), "error output hasn't error description")
			}
		}
	})
}

func TestTelegramOnError(t *testing.T) {
	t.Run("noContext", func(t *testing.T) {
		TelegramOnError(errors.New("dummy error"), nil)

		assert.Equal(t, uint64(1), OnErrorCount.Get())
	})

	t.Run("Context", func(t *testing.T) {
		bot := tele.Bot{}

		ctx := bot.NewContext(tele.Update{
			ID: 123,
		})
		ctx.Set(contextStudentKey, &models.Student{
			Id: 1,
		})

		TelegramOnError(errors.New("dummy error"), ctx)

		assert.Equal(t, uint64(1), OnUpdateErrorCount.Get())
	})
}
