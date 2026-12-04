package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tele "gopkg.in/telebot.v4"
)

const contextTraceKey = "trace"

// thresholds are variables to make them adjustable in tests
var (
	// an update which is handled longer is reported while it is still in progress (e.g. hung HTTP call)
	slowUpdateThreshold = 5 * time.Second
	// waiting for the send rate limiter longer than this is reported
	slowRateLimiterWait = time.Second
	// successful Telegram API calls (except long polling getUpdates) longer than this are reported
	slowTelegramApiCall = 5 * time.Second
	// repeated messages of the same kind (e.g. getUpdates errors in the poller loop) are logged once per interval
	diagnosticLogInterval = 30 * time.Second
)

type traceStage struct {
	name     string
	duration time.Duration
}

// updateTrace collects timings of the handling stages of one incoming update
// to log where the time was spent and why the user did not receive an answer.
type updateTrace struct {
	mutex        sync.Mutex
	title        string
	start        time.Time
	currentStage string
	stages       []traceStage
	notes        []string
}

func newUpdateTrace(c tele.Context) *updateTrace {
	return &updateTrace{
		title: describeUpdate(c),
		start: time.Now(),
	}
}

func getTrace(c tele.Context) *updateTrace {
	if c == nil {
		return nil
	}
	trace, _ := c.Get(contextTraceKey).(*updateTrace)
	return trace
}

// begin starts the stage and returns the function which ends it and returns the stage duration. Nil-safe.
func (trace *updateTrace) begin(stage string) func() time.Duration {
	start := time.Now()
	if trace != nil {
		trace.mutex.Lock()
		trace.currentStage = stage
		trace.mutex.Unlock()
	}

	return func() time.Duration {
		duration := time.Since(start)
		trace.add(stage, duration)
		return duration
	}
}

// add records the finished stage. Nil-safe.
func (trace *updateTrace) add(stage string, duration time.Duration) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	trace.stages = append(trace.stages, traceStage{name: stage, duration: duration})
	trace.currentStage = ""
	trace.mutex.Unlock()
}

// note adds the free form detail (e.g. disciplines count) to the trace. Nil-safe.
func (trace *updateTrace) note(format string, a ...any) {
	if trace == nil {
		return
	}
	trace.mutex.Lock()
	trace.notes = append(trace.notes, fmt.Sprintf(format, a...))
	trace.mutex.Unlock()
}

func (trace *updateTrace) summary() string {
	trace.mutex.Lock()
	defer trace.mutex.Unlock()

	parts := make([]string, 0, len(trace.stages)+len(trace.notes)+1)
	for _, stage := range trace.stages {
		parts = append(parts, stage.name+"="+formatDuration(stage.duration))
	}
	if trace.currentStage != "" {
		parts = append(parts, "current_stage="+trace.currentStage)
	}
	parts = append(parts, trace.notes...)

	return strings.Join(parts, " ")
}

func formatDuration(duration time.Duration) string {
	if duration >= time.Millisecond {
		return duration.Round(time.Millisecond).String()
	}
	return duration.Round(time.Microsecond).String()
}

// describeUpdate returns a short description of the update without user's free text (privacy).
func describeUpdate(c tele.Context) string {
	update := c.Update()

	kind := "other"
	switch {
	case update.Callback != nil:
		data := update.Callback.Data
		if update.Callback.Unique != "" {
			data = update.Callback.Unique + "|" + data
		}
		kind = "callback " + strconv.Quote(strings.TrimPrefix(data, "\f"))

	case update.Message != nil:
		kind = "message " + describeMessageText(update.Message.Text)
	}

	chatId := int64(0)
	if chat := c.Chat(); chat != nil {
		chatId = chat.ID
	} else if sender := c.Sender(); sender != nil {
		chatId = sender.ID
	}

	return fmt.Sprintf("update %d (%s, chat %d)", update.ID, kind, chatId)
}

func describeMessageText(text string) string {
	if text == "" {
		return "without text"
	}
	if strings.HasPrefix(text, "/") {
		return strconv.Quote(strings.Fields(text)[0])
	}
	return fmt.Sprintf("text(%d chars)", utf8.RuneCountInString(text))
}

// logThrottle limits repeated log messages of the same kind to one per interval.
type logThrottle struct {
	mutex    sync.Mutex
	interval time.Duration
	entries  map[string]*logThrottleEntry
}

type logThrottleEntry struct {
	lastLoggedAt time.Time
	suppressed   int
}

func newLogThrottle(interval time.Duration) *logThrottle {
	return &logThrottle{
		interval: interval,
		entries:  make(map[string]*logThrottleEntry),
	}
}

// allow reports whether the message of this kind should be logged now
// and how many messages of this kind were suppressed since the last logged one. Nil-safe: always allows.
func (throttle *logThrottle) allow(key string) (allowed bool, suppressed int) {
	if throttle == nil {
		return true, 0
	}

	throttle.mutex.Lock()
	defer throttle.mutex.Unlock()

	entry := throttle.entries[key]
	if entry == nil {
		entry = &logThrottleEntry{}
		throttle.entries[key] = entry
	}

	now := time.Now()
	if !entry.lastLoggedAt.IsZero() && now.Sub(entry.lastLoggedAt) < throttle.interval {
		entry.suppressed++
		return false, 0
	}

	suppressed = entry.suppressed
	entry.suppressed = 0
	entry.lastLoggedAt = now
	return true, suppressed
}

func suppressedSuffix(suppressed int) string {
	if suppressed == 0 {
		return ""
	}
	return fmt.Sprintf(" (%d similar messages suppressed)", suppressed)
}

// telegramApiLogger logs failed and slow Telegram Bot API calls.
// telebot swallows getUpdates errors of the long poller (they are passed to OnError only in verbose mode),
// so without it e.g. "Conflict: terminated by other getUpdates request" (another bot instance with the same token)
// or a webhook set for the bot are invisible: the bot just does not receive updates.
type telegramApiLogger struct {
	transport http.RoundTripper
	out       io.Writer
	outMutex  sync.Mutex
	redactor  *strings.Replacer
	throttle  *logThrottle
}

func newTelegramHttpClient(out io.Writer, token string) *http.Client {
	return &http.Client{
		// the same timeout as telebot sets for the default client
		Timeout:   time.Minute,
		Transport: newTelegramApiLogger(http.DefaultTransport, out, token),
	}
}

func newTelegramApiLogger(transport http.RoundTripper, out io.Writer, token string) *telegramApiLogger {
	return &telegramApiLogger{
		transport: transport,
		out:       out,
		redactor:  newTokenRedactor(token),
		throttle:  newLogThrottle(diagnosticLogInterval),
	}
}

func newTokenRedactor(token string) *strings.Replacer {
	if token == "" {
		return strings.NewReplacer()
	}
	return strings.NewReplacer(token, "<token>")
}

func (logger *telegramApiLogger) RoundTrip(request *http.Request) (*http.Response, error) {
	start := time.Now()
	response, err := logger.transport.RoundTrip(request)
	duration := time.Since(start)

	method := path.Base(request.URL.Path)

	if err != nil {
		// the bot is stopping: telebot cancels the pending requests
		if errors.Is(err, context.Canceled) {
			return response, err
		}

		telegramApiErrorCounter(method).Inc()
		logger.log(
			method+":transport", "Telegram API %s%s failed after %s: %v",
			method, describeRequestChat(request), formatDuration(duration), err,
		)
		return response, err
	}

	if response.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			telegramApiErrorCounter(method).Inc()
			logger.log(
				method+":read", "Telegram API %s%s: HTTP %d, failed to read response after %s: %v",
				method, describeRequestChat(request), response.StatusCode, formatDuration(duration), readErr,
			)
			return nil, readErr
		}
		response.Body = io.NopCloser(bytes.NewReader(body))

		telegramApiErrorCounter(method).Inc()
		logger.log(
			method+":"+strconv.Itoa(response.StatusCode), "Telegram API %s%s: HTTP %d %s in %s",
			method, describeRequestChat(request), response.StatusCode, describeTelegramError(body), formatDuration(duration),
		)

	} else if duration >= slowTelegramApiCall && method != "getUpdates" {
		logger.log(
			method+":slow", "Telegram API %s%s: slow response in %s",
			method, describeRequestChat(request), formatDuration(duration),
		)
	}

	return response, nil
}

func (logger *telegramApiLogger) log(throttleKey string, format string, a ...any) {
	allowed, suppressed := logger.throttle.allow(throttleKey)
	if !allowed {
		return
	}

	message := logger.redactor.Replace(fmt.Sprintf(format, a...)) + suppressedSuffix(suppressed)

	logger.outMutex.Lock()
	_, _ = fmt.Fprintln(logger.out, message)
	logger.outMutex.Unlock()
}

// describeTelegramError extracts the error description from the Bot API error response.
func describeTelegramError(body []byte) string {
	var response struct {
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}

	if err := json.Unmarshal(body, &response); err != nil || response.Description == "" {
		const maxBodyLength = 200
		if len(body) > maxBodyLength {
			body = body[:maxBodyLength]
		}
		return strconv.Quote(string(body))
	}

	description := strconv.Quote(response.Description)
	if response.Parameters.RetryAfter != 0 {
		description += fmt.Sprintf(" (retry after %ds)", response.Parameters.RetryAfter)
	}
	return description
}

// describeRequestChat returns the chat_id of the request (telebot sends JSON payload) to correlate failed calls with users.
func describeRequestChat(request *http.Request) string {
	if request.GetBody == nil {
		return ""
	}

	body, err := request.GetBody()
	if err != nil {
		return ""
	}
	defer body.Close()

	var payload struct {
		ChatId json.RawMessage `json:"chat_id"`
	}
	if json.NewDecoder(body).Decode(&payload) != nil || len(payload.ChatId) == 0 {
		return ""
	}

	return " (chat " + strings.Trim(string(payload.ChatId), `"`) + ")"
}

// traceMiddleware logs every handled update with the result, duration and stage timings.
// If handling takes longer than slowUpdateThreshold, it is reported while still in progress
// (with the current stage), so the hung calls are visible too.
func (controller *TelegramController) traceMiddleware() tele.MiddlewareFunc {
	return func(next tele.HandlerFunc) tele.HandlerFunc {
		return func(c tele.Context) error {
			trace := newUpdateTrace(c)
			c.Set(contextTraceKey, trace)

			watchdog := time.AfterFunc(slowUpdateThreshold, func() {
				SlowUpdateCount.Inc()
				controller.logf(
					"%s: still in progress after %s; %s",
					trace.title, formatDuration(time.Since(trace.start)), trace.summary(),
				)
			})

			err := next(c)
			watchdog.Stop()

			result := "ok"
			if err != nil {
				result = "error: " + controller.redact(err.Error())
			}

			studentId := uint32(0)
			if student := getStudent(c); student != nil {
				studentId = student.Id
			}

			controller.logf(
				"%s: student %d, done in %s; %s; %s",
				trace.title, studentId, formatDuration(time.Since(trace.start)), trace.summary(), result,
			)

			return err
		}
	}
}

// inspectIncomingUpdate is the poller filter: it sees every update received from Telegram, even ones without a handler.
func (controller *TelegramController) inspectIncomingUpdate(update *tele.Update) bool {
	if update.Callback != nil && !controller.isKnownCallback(update.Callback.Data) {
		UnhandledCallbackCount.Inc()
		controller.logf("%s: no handler for the callback, the button click is ignored", describeUpdate(controller.bot.NewContext(*update)))
	} else if controller.debugLogger != nil {
		controller.debugLogger.Log("%s: received", describeUpdate(controller.bot.NewContext(*update)))
	}

	return true
}

func (controller *TelegramController) isKnownCallback(data string) bool {
	if !strings.HasPrefix(data, "\f") {
		return false
	}

	unique, _, _ := strings.Cut(data[1:], "|")
	return unique == controller.markups.disciplineButton.Unique || unique == controller.markups.listButton.Unique
}

func (controller *TelegramController) logf(format string, a ...any) {
	controller.logMutex.Lock()
	defer controller.logMutex.Unlock()
	_, _ = fmt.Fprintf(controller.out, format+"\n", a...)
}

// logThrottledf logs the message of the kind at most once per diagnosticLogInterval.
func (controller *TelegramController) logThrottledf(key string, format string, a ...any) {
	allowed, suppressed := controller.logThrottle.allow(key)
	if allowed {
		controller.logf(format+"%s", append(a, suppressedSuffix(suppressed))...)
	}
}

func (controller *TelegramController) redact(text string) string {
	if controller.bot == nil || controller.bot.Token == "" {
		return text
	}
	return strings.ReplaceAll(text, controller.bot.Token, "<token>")
}
