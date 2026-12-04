package main

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/kneu-messenger-pigeon/client-framework/models"
	"github.com/stretchr/testify/assert"
	tele "gopkg.in/telebot.v4"
	"io"
	"net/http"
	"net/http/httptest"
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

// fakeTelegramApi is a local Telegram Bot API for runApp, so the test never sends requests to api.telegram.org.
// It answers getUpdates like a long poll: the request is held until the bot cancels it or the test releases the polls.
type fakeTelegramApi struct {
	server *httptest.Server

	polled     chan struct{} // closed on the first getUpdates
	polledOnce sync.Once

	released    chan struct{} // closed to answer the pending and all later getUpdates at once
	releaseOnce sync.Once

	mutex      sync.Mutex
	unexpected []string
}

func newFakeTelegramApi(t *testing.T, token string) *fakeTelegramApi {
	api := &fakeTelegramApi{
		polled:   make(chan struct{}),
		released: make(chan struct{}),
	}

	getUpdatesPath := "/bot" + token + "/getUpdates"
	api.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the server notices that the client has gone (and cancels r.Context()) only once the body is read
		_, _ = io.Copy(io.Discard, r.Body)

		if r.Method != http.MethodPost || r.URL.Path != getUpdatesPath {
			api.mutex.Lock()
			api.unexpected = append(api.unexpected, r.Method+" "+r.URL.Path)
			api.mutex.Unlock()
			http.NotFound(w, r)
			return
		}

		api.polledOnce.Do(func() { close(api.polled) })
		select {
		case <-r.Context().Done(): // the bot has cancelled the poll on stop
			return
		case <-api.released:
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"result":[]}`)
	}))

	// cleanups run in reverse order: answer the held polls first, as Close waits for all active requests
	t.Cleanup(api.server.Close)
	t.Cleanup(api.release)

	return api
}

func (api *fakeTelegramApi) release() {
	api.releaseOnce.Do(func() { close(api.released) })
}

func (api *fakeTelegramApi) isPolled() bool {
	select {
	case <-api.polled:
		return true
	default:
		return false
	}
}

func (api *fakeTelegramApi) unexpectedRequests() []string {
	api.mutex.Lock()
	defer api.mutex.Unlock()
	return append([]string(nil), api.unexpected...)
}

func TestRunApp(t *testing.T) {
	const telegramToken = "test-token"

	setTestEnvVars := func() {
		loadTestBaseConfigVars()
		_ = os.Setenv("TELEGRAM_TOKEN", telegramToken)
		_ = os.Setenv("TELEGRAM_OFFLINE", "1")
	}

	t.Run("Run with mock config", func(t *testing.T) {
		setTestEnvVars()

		// the offline mode skips only getMe: the long poller still calls getUpdates, so point the bot to a local fake
		telegramApi := newFakeTelegramApi(t, telegramToken)
		t.Setenv("TELEGRAM_URL", telegramApi.server.URL)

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

			// stop the bot after its first poll, so the test checks that the bot polls the configured API
			select {
			case <-telegramApi.polled:
			case <-time.After(time.Minute): // only a guard against a hang: the poll assertion below fails
			}
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGINT)

			// telebot cancels the pending poll on Stop() only if the request's cancel goroutine has already
			// read the bot's stop channel (it is nil before Start() and reset by Stop()); answer all polls
			// from now on, so runApp returns without relying on that cancellation or the HTTP client timeout
			telegramApi.release()
		}()

		err := runApp(&out)
		close(runAppDone)

		// runApp returns after Executor has waited for all of its goroutines, so the output is complete
		outputString := out.String()
		fmt.Println(outputString)

		assert.NoError(t, err)
		assert.Contains(t, outputString, TelegramControllerStartedMessage)
		assert.Contains(t, outputString, "Started consuming ")

		assert.True(t, telegramApi.isPolled(), "the bot has not polled the fake Telegram API")
		assert.Empty(t, telegramApi.unexpectedRequests(), "unexpected requests to the Telegram API")
		// telegramApiLogger reports every failed Telegram API call (except cancelled ones) to out
		assert.NotContains(t, outputString, "Telegram API ")
	})

	t.Run("Run with wrong env file", func(t *testing.T) {
		// .env is a directory, so loading it fails; the dir is per test,
		// as a shared one may be removed by a concurrent run of the package
		tmpDir := t.TempDir()
		err := os.Mkdir(tmpDir+"/.env", os.ModePerm)
		if !assert.NoErrorf(t, err, "Failed to create %s/.env: %s", tmpDir, err) {
			return
		}
		t.Chdir(tmpDir)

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
	// the counters are package-level metrics: check the increment, not the absolute value (go test -count > 1)
	t.Run("noContext", func(t *testing.T) {
		onErrorCount := OnErrorCount.Get()
		TelegramOnError(errors.New("dummy error"), nil)

		assert.Equal(t, onErrorCount+1, OnErrorCount.Get())
	})

	t.Run("Context", func(t *testing.T) {
		bot := tele.Bot{}

		ctx := bot.NewContext(tele.Update{
			ID: 123,
		})
		ctx.Set(contextStudentKey, &models.Student{
			Id: 1,
		})

		onUpdateErrorCount := OnUpdateErrorCount.Get()
		TelegramOnError(errors.New("dummy error"), ctx)

		assert.Equal(t, onUpdateErrorCount+1, OnUpdateErrorCount.Get())
	})
}
