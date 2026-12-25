package main

import (
	"errors"
	"net/http"
	"time"
)

// Docker checks availability even while the API reports a degraded database.
func checkCoreHealth(address string) error {
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(address)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("agent API is unavailable")
	}
	return nil
}
