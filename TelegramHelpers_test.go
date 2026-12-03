package main

import (
	framework "github.com/kneu-messenger-pigeon/client-framework"
	"github.com/kneu-messenger-pigeon/client-framework/models"
	scoreApi "github.com/kneu-messenger-pigeon/score-api"
	"github.com/stretchr/testify/assert"
	"testing"
	"time"
)

func Test_EscapeMarkDown(t *testing.T) {
	t.Run("usual", func(t *testing.T) {
		input := "Задачі ~прикладного~ системного аналізу: 50\nрейтинг #1/20."
		expected := "Задачі ~прикладного~ системного аналізу: 50\nрейтинг \\#1/20\\."

		assert.Equal(t, expected, escapeMarkDown(input))
	})

	t.Run("brackets-with-leading-space", func(t *testing.T) {
		input := "Бали: *3* _(було 1)_"
		expected := "Бали: *3* _\\(було 1\\)_"

		assert.Equal(t, expected, escapeMarkDown(input))
	})

	t.Run("brackets-without-leading-space", func(t *testing.T) {
		input := "Бали: 3(було 1)"
		expected := "Бали: 3\\(було 1\\)"

		assert.Equal(t, expected, escapeMarkDown(input))
	})

	t.Run("links", func(t *testing.T) {
		input := "Бали: 3 (було 1) ото таке [3 та 3].\n" +
			"Перевіряйте оцінки в [офіційному журналі успішності КНЕУ](https://cutt.ly/Dekanat)"
		expected := "Бали: 3 \\(було 1\\) ото таке \\[3 та 3\\]\\.\n" +
			"Перевіряйте оцінки в [офіційному журналі успішності КНЕУ](https://cutt\\.ly/Dekanat)"

		assert.Equal(t, expected, escapeMarkDown(input))
	})

}

func Test_EscapeMarkDownValue(t *testing.T) {
	input := "a\\b_c*d[e]f(g)h~i`j>k#l+m-n=o|p{q}r.s!t"
	expected := "a\\\\b\\_c\\*d\\[e\\]f\\(g\\)h\\~i\\`j\\>k\\#l\\+m\\-n\\=o\\|p\\{q\\}r\\.s\\!t"

	assert.Equal(t, expected, escapeMarkDownValue(input))
	assert.Equal(t, "Наноекономіка", escapeMarkDownValue("Наноекономіка"))
}

func Test_ComposeWithMarkDownEscaping(t *testing.T) {
	composer := framework.NewMessageComposer(framework.MessageComposerConfig{})
	composer.SetPostFilter(escapeMarkDown)
	composer.SetValueEscaper(escapeMarkDownValue)

	t.Run("score_changed_with_reserved_chars_in_names", func(t *testing.T) {
		err, message := composer.ComposeScoreChanged(models.ScoreChangedMessageData{
			Discipline: scoreApi.Discipline{
				Id:   110,
				Name: "Іноземна мова | English *B2* [new](x)",
			},
			Score: scoreApi.Score{
				Lesson: scoreApi.Lesson{
					Id:   456,
					Date: time.Date(2023, 5, 12, 0, 0, 0, 0, time.Local),
					Type: scoreApi.LessonType{
						Id:       28,
						LongName: "Практичне_заняття",
					},
				},
				FirstScore: floatPointer(5.5),
			},
		})

		assert.NoError(t, err)
		assert.Equal(
			t,
			`Новий запис: Іноземна мова \| English \*B2\* \[new\]\(x\), заняття 12\.05\.2023 _Практичне\_заняття_: 5\.5`,
			message,
		)
	})

	t.Run("welcome_anonymous_link", func(t *testing.T) {
		err, message := composer.ComposeWelcomeAnonymousMessage(models.WelcomeAnonymousMessageData{
			AuthUrl:  "https://auth.kneu.test/oauth?redirect_uri=x&state=a)b",
			ExpireAt: time.Date(2024, 5, 15, 16, 25, 0, 0, time.Local),
		})

		assert.NoError(t, err)
		assert.Contains(
			t, message,
			`[пройти авторизацію на сайті КНЕУ](https://auth\.kneu\.test/oauth?redirect\_uri\=x&state\=a\)b)\.`,
		)
		assert.Contains(t, message, `до 16:25\.`)
	})
}
