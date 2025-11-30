package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ilyakaznacheev/cleanenv"
)

const (
	telegramAlertMessageTemplate   = "⚠️ External change detected:\nStatus: %d\nResponse: %s"
	telegramDefaultMessageTemplate = "✅ Last check: %s\nResponse: %s"
)

var (
	lastAlertTime int64
	alertCooldown = int64(1800)
	lastMessageID string
)

func main() {
	cfg := &struct {
		Telegram struct {
			Token         string `env:"AVIAPOLL_TELEGRAM_BOT_TOKEN" env-required:"true"`
			ChatID        string `env:"AVIAPOLL_TELEGRAM_CHAT_ID" env-required:"true"`
			LastMessageID string `env:"AVIAPOLL_TELEGRAM_LAST_MESSAGE_ID" env-default:"64"`
		}

		Service struct {
			Interval time.Duration `env:"AVIAPOLL_INTERVAL" env-default:"15s"`
		}
	}{}

	if err := cleanenv.ReadConfig(".env", cfg); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Fatalf("failed read config: %v", err)
		}

		if err = cleanenv.ReadEnv(cfg); err != nil {
			log.Fatalf("failed read env: %v", err)
		}
	}

	lastMessageID = cfg.Telegram.LastMessageID

	rl := rusline{
		hc: &http.Client{Timeout: 30 * time.Second},
	}

	tb := telegramBot{
		hc:     &http.Client{Timeout: 10 * time.Second},
		token:  cfg.Telegram.Token,
		chatID: cfg.Telegram.ChatID,
	}

	fmt.Println("Starting monitoring...")

	for {
		poll(&rl, &tb)
		time.Sleep(cfg.Service.Interval)
	}
}

func poll(rl *rusline, tb *telegramBot) {
	resp, err := rl.makeRequest()
	if err != nil {
		fmt.Printf("❌ check | Error: %v\n", err)
	}

	currentTime := time.Now()
	currentTimeUnix := currentTime.Unix()

	fmt.Printf("ts: %s | ✅ check | HTTP Code: %d | Response: %s\n", currentTime.String(), resp.statusCode, resp.body)

	if resp.statusCode != http.StatusOK && !strings.Contains(resp.body, `"error":"web.search.nullPricing"`) {
		timeSinceLastAlert := currentTimeUnix - lastAlertTime

		if timeSinceLastAlert >= alertCooldown {
			if err := tb.sendAlert(resp); err != nil {
				fmt.Printf("❌ send alert | Error: %v\n", err)

				return
			}

			lastMessageID = ""
			lastAlertTime = currentTimeUnix
		}
	} else {
		if lastMessageID != "" {
			if err := tb.editMessage(resp.body); err != nil {
				fmt.Printf("❌ edit message | Error: %v\n", err)
			}

		} else {
			if err := tb.sendNormal(resp.body); err != nil {
				fmt.Printf("❌ send message | Error: %v\n", err)
			}
		}
	}
}

type ruslineResponse struct {
	body       string
	statusCode int
}

type rusline struct {
	hc *http.Client
}

func (r *rusline) makeRequest() (*ruslineResponse, error) {
	data := `searchGroupId=standard&segmentsCount=1&date%5B0%5D=28.12.2025&origin-city-code%5B0%5D=LED&destination-city-code%5B0%5D=HMA&adultsCount=1&childrenCount=0&infantsWithSeatCount=0&infantsWithoutSeatCount=0`

	req, err := http.NewRequest("POST", "https://ticket.rusline.aero/websky/json/search-variants-mono-brand-cartesian", bytes.NewBufferString(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %v", err)
	}

	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded;charset=UTF-8")
	req.Header.Set("Origin", "https://ticket.rusline.aero")
	req.Header.Set("Referer", "https://ticket.rusline.aero/websky/search?lang=ru")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36")

	resp, err := r.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to do request: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	return &ruslineResponse{
		body:       string(body),
		statusCode: resp.StatusCode,
	}, nil
}

type telegramResponse struct {
	Result struct {
		MessageID int `json:"message_id"`
	} `json:"result"`
}

type telegramEndpoint string

const (
	sendMessage     telegramEndpoint = "sendMessage"
	editMessageText telegramEndpoint = "editMessageText"
)

type telegramBot struct {
	hc     *http.Client
	token  string
	chatID string
}

func (tb *telegramBot) sendAlert(resp *ruslineResponse) error {
	text := fmt.Sprintf(telegramAlertMessageTemplate, resp.statusCode, truncate(resp.body, 3900))
	_, err := tb.sendRequest(sendMessage, map[string]string{"text": text})

	return err
}

func (tb *telegramBot) sendNormal(body string) error {
	text := fmt.Sprintf(telegramDefaultMessageTemplate, time.Now().Format("15:04:05"), truncate(body, 3900))

	resp, err := tb.sendRequest(sendMessage, map[string]string{"text": text})
	if err != nil {
		return fmt.Errorf("send request error: %w, response: %s", err, resp)
	}

	var telegramResp telegramResponse
	if err := json.Unmarshal([]byte(resp), &telegramResp); err != nil {
		return fmt.Errorf("unmarshal error: %w, response: %s", err, resp)
	}

	lastMessageID = strconv.Itoa(telegramResp.Result.MessageID)

	fmt.Printf("Last message ID: %s\n", lastMessageID)

	return nil
}

func (tb *telegramBot) editMessage(body string) error {
	text := fmt.Sprintf(telegramDefaultMessageTemplate, time.Now().Format("15:04:05"), truncate(body, 3900))
	param := map[string]string{
		"message_id": lastMessageID,
		"text":       text,
	}

	if _, err := tb.sendRequest(editMessageText, param); err != nil {
		return fmt.Errorf("send request error: %w", err)
	}

	return nil
}

func (tb *telegramBot) sendRequest(endpoint telegramEndpoint, data map[string]string) (string, error) {
	url := fmt.Sprintf("https://api.telegram.org/bot%s/%s", tb.token, endpoint)

	formData := bytes.NewBufferString("")
	for k, v := range data {
		if formData.Len() > 0 {
			formData.WriteString("&")
		}
		formData.WriteString(fmt.Sprintf("%s=%s", k, v))
	}
	formData.WriteString(fmt.Sprintf("&chat_id=%s", tb.chatID))

	req, _ := http.NewRequest("POST", url, formData)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := tb.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to do request: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	return string(body), nil
}

func truncate(s string, length int) string {
	if len(s) <= length {
		return s
	}
	return s[:length]
}
