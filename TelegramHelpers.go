package main

import (
	"errors"
	tele "gopkg.in/telebot.v4"
	"regexp"
	"strconv"
	"strings"
)

func makeChatId(chatId string) tele.ChatID {
	chatIdInt, _ := strconv.ParseInt(chatId, 10, 0)
	return tele.ChatID(chatIdInt)
}

func makeInt64(input string) int64 {
	output, _ := strconv.ParseInt(input, 10, 0)
	return output
}

/** @see https://regex101.com/r/5zFBzu/1 */
var unEscapeMarkDownLinks = regexp.MustCompile(`(?m)\\\[([^\[\]]*)\\\]\\\(([^\)]*)\\\)`)
var unEscapeMarkDownLinksSubstitution = "[$1]($2)"

func escapeMarkDown(markdownStr string) string {
	// do not escape special chars to keep format: * bold; _ italic; ~strikethrough; | - spoiler;
	escapeChar := []string{"[", "]", "(", ")", ">", "#", "+", "-", "=", "{", "}", ".", "!", "`"}
	for _, char := range escapeChar {
		if strings.Contains(markdownStr, char) {
			markdownStr = strings.ReplaceAll(markdownStr, char, "\\"+char)
		}
	}

	// drop escaping from inline links
	markdownStr = unEscapeMarkDownLinks.ReplaceAllString(markdownStr, unEscapeMarkDownLinksSubstitution)

	return markdownStr
}

/** @see https://core.telegram.org/bots/api#markdownv2-style */
var markDownValueEscaper = strings.NewReplacer(
	`\`, `\\`, "_", `\_`, "*", `\*`, "[", `\[`, "]", `\]`, "(", `\(`, ")", `\)`, "~", `\~`, "`", "\\`",
	">", `\>`, "#", `\#`, "+", `\+`, "-", `\-`, "=", `\=`, "|", `\|`, "{", `\{`, "}", `\}`, ".", `\.`, "!", `\!`,
)

// markDownUrlValueEscaper escapes URL values the same way as escapeMarkDown did for inline links before values
// got their own escaper: "_", "*", "~" and "|" stay as is. Inside the (...) part of an inline link Telegram
// does not parse markup (only ")" and "\" must be escaped), so the link stays valid and keeps its long-standing format.
var markDownUrlValueEscaper = strings.NewReplacer(
	`\`, `\\`, "[", `\[`, "]", `\]`, "(", `\(`, ")", `\)`, ">", `\>`, "#", `\#`, "+", `\+`, "-", `\-`, "=", `\=`,
	"{", `\{`, "}", `\}`, ".", `\.`, "!", `\!`, "`", "\\`",
)

// escapeMarkDownValue escapes all MarkdownV2 special chars: values (discipline names, etc.) are plain text
// and must not be parsed as markup.
// URL values (e.g. the auth link) are printed only inside inline links, so they are escaped as link URLs.
func escapeMarkDownValue(value string) string {
	if isUrlValue(value) {
		return markDownUrlValueEscaper.Replace(value)
	}

	return markDownValueEscaper.Replace(value)
}

func isUrlValue(value string) bool {
	return (strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://")) &&
		!strings.ContainsAny(value, " \t\r\n")
}

func isBlockedByUserErr(err error) bool {
	var botError *tele.Error
	_ = errors.As(err, &botError)
	switch botError {
	case tele.ErrChatNotFound, tele.ErrBlockedByUser, tele.ErrUserIsDeactivated:
		// rewrite error to result of userLogoutHandler.Handle
		return true
	}
	return false
}
