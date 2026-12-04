package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/h2non/gock"
	authorizerMocks "github.com/kneu-messenger-pigeon/authorizer-client/mocks"
	"github.com/kneu-messenger-pigeon/client-framework/mocks"
	scoreApi "github.com/kneu-messenger-pigeon/score-api"
	scoreMocks "github.com/kneu-messenger-pigeon/score-client/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"golang.org/x/time/rate"
	tele "gopkg.in/telebot.v3"
)

func setTestVar[T any](t *testing.T, variable *T, value T) {
	original := *variable
	*variable = value
	t.Cleanup(func() {
		*variable = original
	})
}

func TestDescribeUpdate(t *testing.T) {
	bot := &tele.Bot{}
	describe := func(update tele.Update) string {
		return describeUpdate(bot.NewContext(update))
	}

	message := getTestSampleMessage()

	message.Text = listCommand + " Мої результати"
	assert.Equal(t, `update 7 (message "/list", chat 1238989)`, describe(tele.Update{ID: 7, Message: &message}))

	message.Text = "Привіт, мій пароль 123"
	assert.Equal(t, `update 7 (message text(22 chars), chat 1238989)`, describe(tele.Update{ID: 7, Message: &message}))

	message.Text = ""
	assert.Equal(t, `update 7 (message without text, chat 1238989)`, describe(tele.Update{ID: 7, Message: &message}))

	// callback after routing by telebot
	assert.Equal(t, `update 8 (callback "discipline|199", chat 1238989)`, describe(tele.Update{
		ID: 8, Callback: &tele.Callback{Unique: "discipline", Data: "199", Message: &message, Sender: message.Sender},
	}))

	// raw callback, as received from Telegram
	assert.Equal(t, `update 8 (callback "discipline|199", chat 1238989)`, describe(tele.Update{
		ID: 8, Callback: &tele.Callback{Data: "\fdiscipline|199", Message: &message, Sender: message.Sender},
	}))

	// callback without message: chat is taken from the sender
	assert.Equal(t, `update 9 (callback "x", chat 1238989)`, describe(tele.Update{
		ID: 9, Callback: &tele.Callback{Data: "x", Sender: message.Sender},
	}))

	assert.Equal(t, `update 10 (other, chat 0)`, describe(tele.Update{ID: 10}))
}

func TestLogThrottle(t *testing.T) {
	throttle := newLogThrottle(time.Millisecond * 50)

	allowed, suppressed := throttle.allow("a")
	assert.True(t, allowed)
	assert.Equal(t, 0, suppressed)

	allowed, _ = throttle.allow("a")
	assert.False(t, allowed)
	allowed, _ = throttle.allow("a")
	assert.False(t, allowed)

	// another kind is not throttled
	allowed, _ = throttle.allow("b")
	assert.True(t, allowed)

	time.Sleep(time.Millisecond * 60)
	allowed, suppressed = throttle.allow("a")
	assert.True(t, allowed)
	assert.Equal(t, 2, suppressed)

	var nilThrottle *logThrottle
	allowed, suppressed = nilThrottle.allow("a")
	assert.True(t, allowed)
	assert.Equal(t, 0, suppressed)
}

func TestUpdateTrace(t *testing.T) {
	t.Run("nil_safe", func(t *testing.T) {
		var trace *updateTrace
		assert.NotPanics(t, func() {
			trace.begin("stage")()
			trace.add("stage", time.Second)
			trace.note("note %d", 1)
		})
		assert.Nil(t, getTrace(nil))
	})

	t.Run("summary", func(t *testing.T) {
		trace := &updateTrace{}
		trace.add("first", time.Millisecond*1500)
		trace.add("second", time.Microsecond*15)
		trace.note("items=%d", 3)
		trace.begin("third")

		assert.Equal(t, "first=1.5s second=15µs current_stage=third items=3", trace.summary())
	})
}

type roundTripperFunc func(request *http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errors.New("read failed")
}

func TestTelegramApiLogger(t *testing.T) {
	const token = "123:secret-token"

	newRequest := func(method string, body string) *http.Request {
		request, _ := http.NewRequest(
			http.MethodPost, "https://api.telegram.test/bot"+token+"/"+method, bytes.NewBufferString(body),
		)
		return request
	}

	newResponse := func(statusCode int, body string) *http.Response {
		return &http.Response{StatusCode: statusCode, Body: io.NopCloser(strings.NewReader(body))}
	}

	t.Run("error_response", func(t *testing.T) {
		out := &bytes.Buffer{}
		errorBody := `{"ok":false,"error_code":409,"description":"Conflict: terminated by other getUpdates request; make sure that only one bot instance is running"}`
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return newResponse(http.StatusConflict, errorBody), nil
		}), out, token)

		errorCount := telegramApiErrorCounter("getUpdates").Get()

		response, err := logger.RoundTrip(newRequest("getUpdates", `{"offset":"1","timeout":"30"}`))
		assert.NoError(t, err)

		// the response body is still readable by telebot
		body, _ := io.ReadAll(response.Body)
		assert.Equal(t, errorBody, string(body))

		assert.Contains(
			t, out.String(),
			`Telegram API getUpdates: HTTP 409 "Conflict: terminated by other getUpdates request; make sure that only one bot instance is running" in `,
		)
		assert.Equal(t, errorCount+1, telegramApiErrorCounter("getUpdates").Get())

		// the poller repeats the failed request in a loop: the same errors are throttled
		out.Reset()
		for i := 0; i < 3; i++ {
			_, _ = logger.RoundTrip(newRequest("getUpdates", `{}`))
		}
		assert.Empty(t, out.String())
		assert.Equal(t, errorCount+4, telegramApiErrorCounter("getUpdates").Get())
	})

	t.Run("error_response_with_chat_and_retry_after", func(t *testing.T) {
		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return newResponse(
				http.StatusTooManyRequests,
				`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 17","parameters":{"retry_after":17}}`,
			), nil
		}), out, token)

		_, err := logger.RoundTrip(newRequest("sendMessage", `{"chat_id":"1238989","text":"test"}`))
		assert.NoError(t, err)
		assert.Contains(
			t, out.String(),
			`Telegram API sendMessage (chat 1238989): HTTP 429 "Too Many Requests: retry after 17" (retry after 17s) in `,
		)
	})

	t.Run("not_json_error_response", func(t *testing.T) {
		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return newResponse(http.StatusBadGateway, `<html>502 Bad Gateway</html>`), nil
		}), out, token)

		_, err := logger.RoundTrip(newRequest("sendMessage", `not json`))
		assert.NoError(t, err)
		assert.Contains(t, out.String(), `Telegram API sendMessage: HTTP 502 "<html>502 Bad Gateway</html>" in `)
	})

	t.Run("transport_error_with_token_redacted", func(t *testing.T) {
		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, errors.New("dial " + request.URL.String() + ": i/o timeout")
		}), out, token)

		_, err := logger.RoundTrip(newRequest("getUpdates", `{}`))
		assert.Error(t, err)
		assert.Contains(t, out.String(), "Telegram API getUpdates failed after ")
		assert.Contains(t, out.String(), "https://api.telegram.test/bot<token>/getUpdates: i/o timeout")
		assert.NotContains(t, out.String(), token)
	})

	t.Run("canceled_on_stop_is_not_logged", func(t *testing.T) {
		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return nil, context.Canceled
		}), out, token)

		_, err := logger.RoundTrip(newRequest("getUpdates", `{}`))
		assert.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, out.String())
	})

	t.Run("read_error_response", func(t *testing.T) {
		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(failingReader{})}, nil
		}), out, token)

		response, err := logger.RoundTrip(newRequest("sendMessage", `{}`))
		assert.Nil(t, response)
		assert.EqualError(t, err, "read failed")
		assert.Contains(t, out.String(), "Telegram API sendMessage: HTTP 502, failed to read response after ")
	})

	t.Run("success", func(t *testing.T) {
		setTestVar(t, &slowTelegramApiCall, time.Hour)

		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return newResponse(http.StatusOK, `{"ok":true}`), nil
		}), out, token)

		_, err := logger.RoundTrip(newRequest("sendMessage", `{}`))
		assert.NoError(t, err)
		assert.Empty(t, out.String())
	})

	t.Run("slow_success", func(t *testing.T) {
		setTestVar(t, &slowTelegramApiCall, time.Nanosecond)

		out := &bytes.Buffer{}
		logger := newTelegramApiLogger(roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			time.Sleep(time.Millisecond)
			return newResponse(http.StatusOK, `{"ok":true}`), nil
		}), out, token)

		_, err := logger.RoundTrip(newRequest("sendMessage", `{"chat_id":"5"}`))
		assert.NoError(t, err)
		assert.Contains(t, out.String(), "Telegram API sendMessage (chat 5): slow response in ")

		// long polling is slow by design
		out.Reset()
		_, err = logger.RoundTrip(newRequest("getUpdates", `{}`))
		assert.NoError(t, err)
		assert.Empty(t, out.String())
	})

	t.Run("http_client", func(t *testing.T) {
		client := newTelegramHttpClient(&bytes.Buffer{}, token)
		assert.Equal(t, time.Minute, client.Timeout)
		assert.IsType(t, &telegramApiLogger{}, client.Transport)
	})
}

func TestTelegramController_UpdateDiagnostics(t *testing.T) {
	disciplines := scoreApi.DisciplineScoreResults{
		{Discipline: scoreApi.Discipline{Id: 100, Name: "Капітал!"}},
		{Discipline: scoreApi.Discipline{Id: 110, Name: "Гроші та лихварство"}},
	}

	t.Run("list_success", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		telegramController.userRepository.(*mocks.UserRepositoryInterface).
			On("GetStudent", testTelegramUserIdString).Return(sampleStudent).Once()
		telegramController.scoreClient.(*scoreMocks.ClientInterface).
			On("GetStudentDisciplines", sampleStudent.Id).Return(disciplines, nil)
		telegramController.composer.(*mocks.MessageComposerInterface).
			On("ComposeDisciplinesListMessage", mock.Anything).Return(nil, testMessageText)

		defer gock.Off()
		NewGock().Times(1).Post("/sendMessage").Reply(200).JSON(sendMessageSuccessResponse)

		message := getTestSampleMessage()
		message.Text = listCommand + " Мої результати"
		telegramController.bot.ProcessUpdate(tele.Update{ID: 501, Message: &message})

		assert.True(t, gock.IsDone())

		outString := out.String()
		assert.Contains(t, outString, `update 501 (message "/list", chat 1238989): student 999, done in `)
		for _, stage := range []string{"redis_get_student=", "score_api=", "compose=", "rate_limit_wait=", "telegram_send="} {
			assert.Contains(t, outString, " "+stage)
		}
		assert.Contains(t, outString, " action=DisciplinesListAction disciplines=2 text_length=19; ok\n")
	})

	t.Run("list_score_api_error", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		telegramController.userRepository.(*mocks.UserRepositoryInterface).
			On("GetStudent", testTelegramUserIdString).Return(sampleStudent).Once()
		telegramController.scoreClient.(*scoreMocks.ClientInterface).
			On("GetStudentDisciplines", sampleStudent.Id).
			Return(nil, errors.New(`Get "http://score-api/v1/students/999/disciplines?`+testTelegramToken+`": EOF`))

		defer gock.Off()
		NewGock().Times(0)

		message := getTestSampleMessage()
		message.Text = listCommand
		telegramController.bot.ProcessUpdate(tele.Update{ID: 502, Message: &message})

		assert.Error(t, GetEndClearLastTelegramError())

		outString := out.String()
		assert.Contains(t, outString, `update 502 (message "/list", chat 1238989): student 999, done in `)
		assert.Contains(t, outString, ` action=DisciplinesListAction; error: Get "http://score-api/v1/students/999/disciplines?<token>": EOF`)
		assert.NotContains(t, outString, "telegram_send=")
		assert.NotContains(t, outString, testTelegramToken)
	})

	t.Run("scores_api_error_removes_reply_markup", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		telegramController.userRepository.(*mocks.UserRepositoryInterface).
			On("GetStudent", testTelegramUserIdString).Return(sampleStudent).Once()
		telegramController.scoreClient.(*scoreMocks.ClientInterface).
			On("GetStudentDiscipline", sampleStudent.Id, 199).
			Return(scoreApi.DisciplineScoreResult{}, errors.New("API error: discipline not found"))

		defer gock.Off()
		NewGock().Times(1).Post("/editMessageReplyMarkup").Reply(200).JSON(sendMessageSuccessResponse)

		message := getTestSampleMessage()
		telegramController.bot.ProcessUpdate(tele.Update{
			ID:      503,
			Message: &message,
			Callback: &tele.Callback{
				Data:    "\f" + telegramController.markups.disciplineButton.Unique + "|199",
				Message: &message,
				Sender:  message.Sender,
			},
		})

		assert.True(t, gock.IsDone())
		assert.Error(t, GetEndClearLastTelegramError())
		assert.Contains(
			t, out.String(),
			" action=DisciplineScoresAction reply_markup_removed; error: API error: discipline not found\n",
		)
		assert.Contains(t, out.String(), " remove_reply_markup=")
	})

	t.Run("not_private_chat", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		message := getTestSampleMessage()
		message.Text = listCommand
		message.Chat.Type = tele.ChatGroup
		telegramController.bot.ProcessUpdate(tele.Update{ID: 504, Message: &message})

		assert.Contains(t, out.String(), `update 504 (message "/list", chat 1238989): student 0, done in `)
		assert.Contains(t, out.String(), " ignored_not_private_chat=group; ok\n")
	})

	t.Run("anonymous_user", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		telegramController.userRepository.(*mocks.UserRepositoryInterface).
			On("GetStudent", testTelegramUserIdString).Return(nil).Once()
		telegramController.authorizerClient.(*authorizerMocks.ClientInterface).
			On("GetAuthUrl", testTelegramUserIdString, mock.Anything).
			Return("", time.Time{}, errors.New("authorizer is down"))

		message := getTestSampleMessage()
		message.Text = listCommand
		telegramController.bot.ProcessUpdate(tele.Update{ID: 505, Message: &message})

		assert.Error(t, GetEndClearLastTelegramError())
		assert.Contains(t, out.String(), `update 505 (message "/list", chat 1238989): student 0, done in `)
		assert.Contains(t, out.String(), " authorizer_api=")
		assert.Contains(t, out.String(), " anonymous_user action=WelcomeAnonymousAction; error: authorizer is down\n")
	})

	t.Run("slow_update_is_reported_while_in_progress", func(t *testing.T) {
		setTestVar(t, &slowUpdateThreshold, time.Millisecond*20)

		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		telegramController.userRepository.(*mocks.UserRepositoryInterface).
			On("GetStudent", testTelegramUserIdString).Return(sampleStudent).Once()
		telegramController.scoreClient.(*scoreMocks.ClientInterface).
			On("GetStudentDisciplines", sampleStudent.Id).
			After(time.Millisecond*200).
			Return(nil, errors.New("timeout"))

		slowUpdateCount := SlowUpdateCount.Get()

		message := getTestSampleMessage()
		message.Text = listCommand
		telegramController.bot.ProcessUpdate(tele.Update{ID: 506, Message: &message})

		assert.Error(t, GetEndClearLastTelegramError())

		telegramController.logMutex.Lock()
		outString := out.String()
		telegramController.logMutex.Unlock()

		assert.Contains(t, outString, `update 506 (message "/list", chat 1238989): still in progress after `)
		assert.Contains(t, outString, " current_stage=score_api action=DisciplinesListAction\n")
		assert.Equal(t, slowUpdateCount+1, SlowUpdateCount.Get())
	})

	t.Run("unhandled_callback", func(t *testing.T) {
		telegramController := CreateTelegramController(t)
		out := telegramController.out.(*bytes.Buffer)

		message := getTestSampleMessage()
		unhandledCallbackCount := UnhandledCallbackCount.Get()

		for _, data := range []string{
			"\f" + telegramController.markups.disciplineButton.Unique + "|199",
			"\f" + telegramController.markups.listButton.Unique,
		} {
			assert.True(t, telegramController.inspectIncomingUpdate(&tele.Update{
				ID: 507, Callback: &tele.Callback{Data: data, Message: &message, Sender: message.Sender},
			}))
		}
		assert.Empty(t, out.String())
		assert.Equal(t, unhandledCallbackCount, UnhandledCallbackCount.Get())

		for _, data := range []string{"\fold_button|1", "legacy"} {
			assert.True(t, telegramController.inspectIncomingUpdate(&tele.Update{
				ID: 508, Callback: &tele.Callback{Data: data, Message: &message, Sender: message.Sender},
			}))
		}
		assert.Contains(
			t, out.String(),
			`update 508 (callback "old_button|1", chat 1238989): no handler for the callback, the button click is ignored`,
		)
		assert.Contains(
			t, out.String(),
			`update 508 (callback "legacy", chat 1238989): no handler for the callback, the button click is ignored`,
		)
		assert.Equal(t, unhandledCallbackCount+2, UnhandledCallbackCount.Get())

		// messages are passed to the debug logger only
		out.Reset()
		message.Text = listCommand
		assert.True(t, telegramController.inspectIncomingUpdate(&tele.Update{ID: 509, Message: &message}))
		assert.Empty(t, out.String())
	})

	t.Run("rate_limiter_wait", func(t *testing.T) {
		setTestVar(t, &slowRateLimiterWait, time.Millisecond*10)

		telegramController := CreateTelegramController(t)
		telegramController.rateLimiter = rate.NewLimiter(rate.Every(time.Millisecond*50), 1)
		out := telegramController.out.(*bytes.Buffer)

		defer gock.Off()
		NewGock().Times(2).Post("/sendMessage").Reply(200).JSON(sendMessageSuccessResponse)

		trace := &updateTrace{}
		for i := 0; i < 2; i++ {
			_, err := telegramController.send(trace, tele.ChatID(testTelegramUserId), testMessageText)
			assert.NoError(t, err)
		}

		assert.True(t, gock.IsDone())
		assert.Contains(t, out.String(), "send: waited ")
		assert.Contains(t, out.String(), " for the rate limiter, 0 more messages are waiting\n")
		assert.Equal(t, int64(0), sendWaitingCount.Load())
		assert.Equal(t, 4, strings.Count(trace.summary(), "="), trace.summary())
	})
}

func TestDiagnosticsEdgeCases(t *testing.T) {
	t.Run("suppressed_suffix", func(t *testing.T) {
		assert.Equal(t, "", suppressedSuffix(0))
		assert.Equal(t, " (3 similar messages suppressed)", suppressedSuffix(3))
	})

	t.Run("token_redactor", func(t *testing.T) {
		assert.Equal(t, "bot/getMe", newTokenRedactor("").Replace("bot/getMe"))
		assert.Equal(t, "bot<token>/getMe", newTokenRedactor("123:abc").Replace("bot123:abc/getMe"))
	})

	t.Run("describe_telegram_error", func(t *testing.T) {
		// long not JSON body is truncated
		assert.Equal(
			t, `"`+strings.Repeat("x", 200)+`"`,
			describeTelegramError([]byte(strings.Repeat("x", 250))),
		)
		// JSON without description
		assert.Equal(t, `"{\"ok\":false}"`, describeTelegramError([]byte(`{"ok":false}`)))
		assert.Equal(
			t, `"Bad Request: chat not found"`,
			describeTelegramError([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`)),
		)
	})

	t.Run("describe_request_chat", func(t *testing.T) {
		newRequest := func(body io.Reader) *http.Request {
			request, _ := http.NewRequest(http.MethodPost, "https://api.telegram.test/bot1/sendMessage", body)
			return request
		}

		assert.Equal(t, " (chat 42)", describeRequestChat(newRequest(strings.NewReader(`{"chat_id":"42"}`))))
		assert.Equal(t, " (chat 42)", describeRequestChat(newRequest(strings.NewReader(`{"chat_id":42}`))))
		assert.Equal(t, "", describeRequestChat(newRequest(strings.NewReader(`not json`))))
		assert.Equal(t, "", describeRequestChat(newRequest(strings.NewReader(`{"text":"x"}`))))

		// streamed body (e.g. multipart upload) can not be read again
		pipeReader, pipeWriter := io.Pipe()
		defer pipeWriter.Close()
		assert.Equal(t, "", describeRequestChat(newRequest(pipeReader)))

		request := newRequest(strings.NewReader(`{"chat_id":"42"}`))
		request.GetBody = func() (io.ReadCloser, error) {
			return nil, errors.New("body is not available")
		}
		assert.Equal(t, "", describeRequestChat(request))
	})

	t.Run("redact", func(t *testing.T) {
		assert.Equal(t, "error 1:x", (&TelegramController{}).redact("error 1:x"))
		assert.Equal(t, "error 1:x", (&TelegramController{bot: &tele.Bot{}}).redact("error 1:x"))
		assert.Equal(t, "error <token>", (&TelegramController{bot: &tele.Bot{Token: "1:x"}}).redact("error 1:x"))
	})

	t.Run("rate_limiter_waiting_gauge", func(t *testing.T) {
		sendWaitingCount.Add(2)
		defer sendWaitingCount.Add(-2)

		assert.Equal(t, float64(2), RateLimiterWaitingGauge.Get())
	})
}
