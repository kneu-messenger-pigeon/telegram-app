package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kneu-messenger-pigeon/authorizer-client"
	framework "github.com/kneu-messenger-pigeon/client-framework"
	"github.com/kneu-messenger-pigeon/client-framework/delayedDeleter/contracts"
	"github.com/kneu-messenger-pigeon/client-framework/models"
	"github.com/kneu-messenger-pigeon/events"
	scoreApi "github.com/kneu-messenger-pigeon/score-api"
	"github.com/kneu-messenger-pigeon/score-client"
	"golang.org/x/time/rate"
	tele "gopkg.in/telebot.v4"
)

const startCommand = "/start"

const listCommand = "/list"

const resetCommand = "/reset"

const TelegramControllerStartedMessage = "Telegram controller started\n"

const sendRetryCount = 5

// sendRateLimit is the max number of messages per second the bot sends (replies and notifications together):
// Telegram allows bots about 30 messages per second, see https://core.telegram.org/bots/faq#my-bot-is-hitting-limits-how-do-i-avoid-this
const sendRateLimit = 30

const SupportInfo = "Підтримка та ідеї: @KneuJournalSupportBot"

type TelegramController struct {
	out                            io.Writer
	debugLogger                    *framework.DebugLogger
	bot                            *tele.Bot
	composer                       framework.MessageComposerInterface
	userRepository                 framework.UserRepositoryInterface
	userLogoutHandler              framework.UserLogoutHandlerInterface
	authorizerClient               authorizer.ClientInterface
	scoreClient                    score.ClientInterface
	welcomeAnonymousDelayedDeleter contracts.DeleterInterface

	rateLimiter     *rate.Limiter
	authRedirectUrl string

	logMutex    sync.Mutex
	logThrottle *logThrottle

	markups struct {
		disciplineButton           *tele.InlineButton
		listButton                 *tele.InlineButton
		disciplineScoreReplyMarkup *tele.ReplyMarkup
		authorizedUserReplyMarkup  *tele.ReplyMarkup
		logoutUserReplyMarkup      *tele.ReplyMarkup
	}
}

func NewTelegramController(serviceContainer *framework.ServiceContainer, bot *tele.Bot, out io.Writer) *TelegramController {
	return &TelegramController{
		out:                            out,
		debugLogger:                    serviceContainer.DebugLogger,
		bot:                            bot,
		composer:                       framework.NewMessageComposer(framework.MessageComposerConfig{}),
		userRepository:                 serviceContainer.UserRepository,
		userLogoutHandler:              serviceContainer.UserLogoutHandler,
		authorizerClient:               serviceContainer.AuthorizerClient,
		scoreClient:                    serviceContainer.ScoreClient,
		welcomeAnonymousDelayedDeleter: serviceContainer.WelcomeAnonymousDelayedDeleter,
		rateLimiter:                    newSendRateLimiter(),
	}
}

func (controller *TelegramController) Init() {
	controller.composer.SetPostFilter(escapeMarkDown)
	controller.composer.SetValueEscaper(escapeMarkDownValue)
	controller.authRedirectUrl = fmt.Sprintf("https://t.me/%s?start", controller.bot.Me.Username)
	controller.logThrottle = newLogThrottle(diagnosticLogInterval)

	controller.markups.disciplineButton = &tele.InlineButton{
		Unique: "discipline",
	}
	controller.markups.listButton = &tele.InlineButton{
		Text:   "Назад",
		Unique: "list",
	}

	controller.markups.disciplineScoreReplyMarkup = &tele.ReplyMarkup{
		OneTimeKeyboard: true,
		InlineKeyboard: [][]tele.InlineButton{
			{*controller.markups.listButton},
		},
	}

	controller.markups.authorizedUserReplyMarkup = &tele.ReplyMarkup{
		ResizeKeyboard: true,
		ReplyKeyboard: [][]tele.ReplyButton{
			{
				{Text: listCommand + " Мої результати"},
			},
		},
	}

	controller.markups.logoutUserReplyMarkup = &tele.ReplyMarkup{
		ResizeKeyboard: true,
		ReplyKeyboard: [][]tele.ReplyButton{
			{
				{Text: startCommand + " Запустити!"},
			},
		},
	}

	controller.setupRoutes()
}

func (controller *TelegramController) Execute(ctx context.Context, wg *sync.WaitGroup) {
	controller.Init()

	// log every received update in debug mode and callbacks without handler (they are silently ignored by telebot)
	controller.bot.Poller = tele.NewMiddlewarePoller(controller.bot.Poller, controller.inspectIncomingUpdate)

	go controller.bot.Start()
	_, _ = fmt.Fprint(controller.out, TelegramControllerStartedMessage)
	<-ctx.Done()
	controller.bot.Stop()
	wg.Done()
}

func (controller *TelegramController) setupRoutes() {
	controller.bot.Use(controller.traceMiddleware())
	controller.bot.Use(onlyPrivateChatMiddleware())
	controller.bot.Use(authMiddleware(controller.userRepository))
	controller.bot.Use(onlyAuthorizedMiddleware(controller.WelcomeAnonymousAction))

	controller.bot.Handle(resetCommand, controller.ResetAction)
	controller.bot.Handle(startCommand, controller.DisciplinesListAction)
	controller.bot.Handle(listCommand, controller.DisciplinesListAction)
	controller.bot.Handle(controller.markups.listButton, controller.DisciplinesListAction)
	controller.bot.Handle(controller.markups.disciplineButton, controller.DisciplineScoresAction)
	controller.bot.Handle(tele.OnText, controller.DisciplinesListAction)
}

func (controller *TelegramController) ResetAction(c tele.Context) error {
	trace := getTrace(c)
	trace.note("action=ResetAction")
	defer trace.begin("logout")()

	return controller.userLogoutHandler.Handle(strconv.FormatInt(c.Chat().ID, 10))
}

func (controller *TelegramController) WelcomeAnonymousAction(c tele.Context) error {
	trace := getTrace(c)
	trace.note("action=WelcomeAnonymousAction")

	endStage := trace.begin("authorizer_api")
	authUrl, expireAt, err := controller.authorizerClient.GetAuthUrl(
		strconv.FormatInt(c.Chat().ID, 10),
		controller.authRedirectUrl,
	)
	endStage()

	if err != nil {
		_, _ = fmt.Fprintf(controller.out, "failed to get Auth url: %v\n", err)
		return err
	}

	err, messageText := controller.composer.ComposeWelcomeAnonymousMessage(
		models.WelcomeAnonymousMessageData{
			AuthUrl:  authUrl,
			ExpireAt: expireAt,
		},
	)
	if err != nil {
		return err
	}

	var message *tele.Message
	message, err = controller.send(trace, c.Recipient(), messageText, tele.Protected, controller.markups.logoutUserReplyMarkup)

	if err != nil {
		return err
	}

	controller.welcomeAnonymousDelayedDeleter.AddToQueue(&contracts.DeleteTask{
		ScheduledAt: expireAt.Unix(),
		MessageId:   int32(message.ID),
		ChatId:      c.Chat().ID,
	})

	return nil
}

func (controller *TelegramController) HandleDeleteTask(task *contracts.DeleteTask) error {
	return controller.bot.Delete(tele.StoredMessage{
		MessageID: strconv.Itoa(int(task.GetMessageId())),
		ChatID:    task.GetChatId(),
	})
}

func (controller *TelegramController) WelcomeAuthorizedAction(event *events.UserAuthorizedEvent) error {
	student := controller.userRepository.GetStudent(event.ClientUserId)

	err, message := controller.composer.ComposeWelcomeAuthorizedMessage(
		models.UserAuthorizedMessageData{
			StudentMessageData: models.NewStudentMessageData(student),
		},
	)
	if err == nil {
		_, err = controller.send(
			nil,
			makeChatId(event.ClientUserId),
			message,
			controller.markups.authorizedUserReplyMarkup,
		)

		if err != nil {
			_, _ = fmt.Fprintf(controller.out, "WelcomeAuthorizedAction failed to send message: %v; text: %s\n", err, message)
		}
	}

	return err
}

func (controller *TelegramController) LogoutFinishedAction(event *events.UserAuthorizedEvent) error {
	err, message := controller.composer.ComposeLogoutFinishedMessage()
	if err == nil {
		_, err = controller.send(nil, makeChatId(event.ClientUserId), message, controller.markups.logoutUserReplyMarkup)

		if err != nil && !isBlockedByUserErr(err) {
			_, _ = fmt.Fprintf(controller.out, "LogoutFinishedAction failed to send message: %v; text: %s\n", err, message)
		}

	}
	return err
}

func (controller *TelegramController) DisciplinesListAction(c tele.Context) error {
	DisciplinesListActionRequestTotal.Inc()

	trace := getTrace(c)
	trace.note("action=DisciplinesListAction")

	student := getStudent(c)

	endStage := trace.begin("score_api")
	disciplines, err := controller.scoreClient.GetStudentDisciplines(student.Id)
	endStage()

	if err == nil {
		trace.note("disciplines=%d", len(disciplines))

		replyMarkup := &tele.ReplyMarkup{
			OneTimeKeyboard: true,
			InlineKeyboard:  make([][]tele.InlineButton, len(disciplines)),
		}

		var disciplineButton *tele.InlineButton

		for i, discipline := range disciplines {
			disciplineButton = controller.markups.disciplineButton.With(strconv.Itoa(discipline.Discipline.Id))
			disciplineButton.Text = discipline.Discipline.Name

			replyMarkup.InlineKeyboard[i] = []tele.InlineButton{
				*disciplineButton,
			}
		}

		var message string
		endStage = trace.begin("compose")
		err, message = controller.composer.ComposeDisciplinesListMessage(
			models.DisciplinesListMessageData{
				StudentMessageData: models.NewStudentMessageData(student),
				Disciplines:        disciplines,
				SupportInfo:        SupportInfo,
			},
		)
		endStage()

		if err == nil {
			trace.note("text_length=%d", utf8.RuneCountInString(message))
			_, err = controller.send(trace, c.Recipient(), message, replyMarkup)
		}
	}

	return err
}

func (controller *TelegramController) DisciplineScoresAction(c tele.Context) error {
	DisciplineScoresActionRequestTotal.Inc()

	trace := getTrace(c)
	trace.note("action=DisciplineScoresAction")

	var message string
	student := getStudent(c)
	disciplineId, _ := strconv.Atoi(c.Callback().Data)

	endStage := trace.begin("score_api")
	discipline, err := controller.scoreClient.GetStudentDiscipline(student.Id, disciplineId)
	endStage()

	if err != nil {
		// the user receives no answer: only buttons of the message are removed
		trace.note("reply_markup_removed")
		endStage = trace.begin("remove_reply_markup")
		controller.removeReplyMarkup(c.Message())
		endStage()
	} else {
		endStage = trace.begin("compose")
		err, message = controller.composer.ComposeDisciplineScoresMessage(
			models.DisciplinesScoresMessageData{
				StudentMessageData: models.NewStudentMessageData(student),
				Discipline:         discipline,
			},
		)
		endStage()

		if err == nil {
			trace.note("text_length=%d", utf8.RuneCountInString(message))
			_, err = controller.send(trace, c.Recipient(), message, controller.markups.disciplineScoreReplyMarkup)
		}
	}

	if err != nil && strings.Contains(err.Error(), "Bad Request: can't parse entities") {
		_, _ = fmt.Fprintf(controller.out, "DisciplineScoresAction failed to send message: %v; text: %s\n", err, message)
	}

	return err
}

func (controller *TelegramController) ScoreChangedAction(
	chatId string, previousMessageId string,
	disciplineScore *scoreApi.DisciplineScore, previousScore *scoreApi.Score,
) (err error, messageId string) {
	messageData := models.ScoreChangedMessageData{
		Discipline: disciplineScore.Discipline,
		Score:      disciplineScore.Score,
		Previous:   *previousScore,
	}

	err, messageText := controller.composer.ComposeScoreChanged(messageData)
	if err == nil {
		disciplineButton := controller.markups.disciplineButton.With(strconv.Itoa(disciplineScore.Discipline.Id))
		disciplineButton.Text = disciplineScore.Discipline.Name

		replyMarkup := &tele.ReplyMarkup{
			OneTimeKeyboard: true,
			InlineKeyboard: [][]tele.InlineButton{
				{
					*disciplineButton,
				},
			},
		}

		chatIdInt64 := makeInt64(chatId)
		var message *tele.Message
		if disciplineScore.Score.IsEqual(previousScore) {
			if previousMessageId != "" {
				err = controller.bot.Delete(tele.StoredMessage{
					MessageID: previousMessageId,
					ChatID:    chatIdInt64,
				})
				controller.debugLogger.Log(
					"ScoreChangedAction: delete message with id %s, chatId %s; err: %v",
					previousMessageId, chatId, err,
				)
			}

		} else if previousMessageId == "" {
			message, err = controller.send(nil, tele.ChatID(chatIdInt64), messageText, replyMarkup)
			controller.debugLogger.Log(
				"ScoreChangedAction: send new message to %s; err: %v; message: %#v",
				chatId, err, message,
			)

		} else {
			message, err = controller.bot.Edit(tele.StoredMessage{
				MessageID: previousMessageId,
				ChatID:    chatIdInt64,
			}, messageText, replyMarkup)

			controller.debugLogger.Log(
				"ScoreChangedAction: edit message with id %s, chatId %s; err: %v; message: %#v",
				previousMessageId, chatId, err, message,
			)

			if errors.Is(err, tele.ErrSameMessageContent) || errors.Is(err, tele.ErrMessageNotModified) {
				_, _ = fmt.Fprintln(controller.out, `Ignore error "message not modified"`)
				return nil, previousMessageId
			}
		}

		err = controller.handleTelegramError(err, chatIdInt64)

		if message != nil {
			return err, strconv.Itoa(message.ID)
		}
	}

	return err, ""
}

// send sends the message with the rate limit and retries on "Too Many Requests" errors.
// trace is the trace of the update being handled; nil for messages not related to an update (e.g. notifications).
func (controller *TelegramController) send(trace *updateTrace, to tele.Recipient, what interface{}, opts ...interface{}) (message *tele.Message, err error) {
	floodError := &tele.FloodError{}

	for i := 0; i < sendRetryCount; i++ {
		err = controller.waitRateLimiter(trace)
		if err != nil {
			RateLimitErrorCount.Inc()
			return nil, err
		}

		endStage := trace.begin("telegram_send")
		message, err = controller.bot.Send(to, what, opts...)
		endStage()

		if errors.As(err, floodError) {
			TooManyRequestsCount.Inc()
			controller.logThrottledf(
				"flood", "send: Telegram returned Too Many Requests, retry after %ds (attempt %d of %d)",
				floodError.RetryAfter, i+1, sendRetryCount,
			)
			endStage = trace.begin("flood_wait")
			time.Sleep(time.Second * time.Duration(floodError.RetryAfter))
			endStage()
			continue
		}

		return message, err
	}

	return nil, err
}

// newSendRateLimiter limits sending to sendRateLimit messages per second.
// Burst 1 spreads messages evenly, so no more than sendRateLimit messages are sent within any second.
func newSendRateLimiter() *rate.Limiter {
	return rate.NewLimiter(sendRateLimit, 1)
}

// waitRateLimiter waits for the send rate limiter. The limiter is shared by replies to users and score change
// notifications, so a big batch of notifications delays replies: long waits are reported to make it visible.
func (controller *TelegramController) waitRateLimiter(trace *updateTrace) error {
	endStage := trace.begin("rate_limit_wait")
	sendWaitingCount.Add(1)
	err := controller.rateLimiter.Wait(context.Background())
	stillWaiting := sendWaitingCount.Add(-1)
	waited := endStage()

	if waited >= slowRateLimiterWait {
		controller.logThrottledf(
			"rate_limiter", "send: waited %s for the rate limiter, %d more messages are waiting",
			formatDuration(waited), stillWaiting,
		)
	}

	return err
}

func (controller *TelegramController) handleTelegramError(err error, chatId int64) error {
	if isBlockedByUserErr(err) {
		// rewrite error to result of userLogoutHandler.Handle
		return controller.userLogoutHandler.Handle(strconv.FormatInt(chatId, 10))
	}

	return err
}

func (controller *TelegramController) removeReplyMarkup(message tele.Editable) {
	if message != nil {
		_, err := controller.bot.EditReplyMarkup(message, nil)
		if err != nil {
			_, _ = fmt.Fprintf(controller.out, "Failed to remove reply markup: %v\n", err)
		}
	}
}
