package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/keybudget"
	log "github.com/sirupsen/logrus"
)

const (
	listURL      = "https://openrouter.ai/api/v1/models"
	maxListBytes = 32 << 20
)

func main() {
	input := flag.String("input", "", "saved copy of the list, in place of fetching it")
	output := flag.String("output", "internal/keybudget/prices.json", "output JSON file")
	flag.Parse()
	if err := run(*input, *output, time.Now()); err != nil {
		log.Errorf("fetch model prices: %v", err)
		os.Exit(1)
	}
}

func run(input, output string, now time.Time) error {
	list, err := readList(input)
	if err != nil {
		return err
	}
	table, err := keybudget.PriceTableFromOpenRouter(list, now)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(table)
	if err != nil {
		return fmt.Errorf("encode prices: %w", err)
	}
	encoded = bytes.ReplaceAll(encoded, []byte(`}],"`), []byte("}],\n\""))
	encoded = bytes.ReplaceAll(encoded, []byte(`"models":{`), []byte("\"models\":{\n"))
	if err = os.WriteFile(output, append(encoded, '\n'), 0o644); err != nil {
		return fmt.Errorf("write prices: %w", err)
	}
	fmt.Printf("%d models written to %s\n", len(table.Models), output)
	return nil
}

func readList(input string) (list []byte, err error) {
	if strings.TrimSpace(input) != "" {
		list, err = os.ReadFile(input)
		if err != nil {
			return nil, fmt.Errorf("read saved list: %w", err)
		}
		return list, nil
	}
	client := &http.Client{Timeout: time.Minute}
	resp, err := client.Get(listURL)
	if err != nil {
		return nil, fmt.Errorf("fetch list: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("close list: %w", errClose)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch list: status %d", resp.StatusCode)
	}
	list, err = io.ReadAll(io.LimitReader(resp.Body, maxListBytes))
	if err != nil {
		return nil, fmt.Errorf("read list: %w", err)
	}
	return list, nil
}
