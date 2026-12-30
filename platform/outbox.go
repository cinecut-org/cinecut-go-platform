package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// Outboxes. A service saves an event for another service in the transaction of the change it is about, and a relay
// posts it afterwards until the other service has it. PostEvents is that call, and Deliver decides what became of
// each event of a batch.

// Answered is a service's answer that is not a success.
type Answered struct {
	Status  int
	Message string
	// Final: the same event would be refused again, however often it is sent.
	Final bool
}

func (a *Answered) Error() string { return fmt.Sprintf("answered %d: %s", a.Status, a.Message) }

// RouteMissingFor is how long a 404 or 405 is taken for a service that is not deployed yet.
const RouteMissingFor = 72 * time.Hour

// FinalAnswer: would sending the same again be refused again? Not after a 401 or 403 (the internal tokens differ,
// which is a setting that somebody will correct), a 408, 425 or 429, or a 5xx. A 404 or 405 is a wrong address or a
// service that is one release behind: it is waited for, for RouteMissingFor. waited: how long the event has waited.
func FinalAnswer(status int, waited time.Duration) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooEarly,
		http.StatusTooManyRequests:
		return false
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return waited > RouteMissingFor
	}
	return status >= 400 && status < 500
}

// PostEvents posts a JSON body to another service's /internal route: nil when it took it, *Answered when it answered
// anything but a success, another error when it could not be reached.
func PostEvents(ctx context.Context, client *http.Client, url, token string, body any, waited time.Duration) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set(HeaderInternalToken, token)
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
	if res.StatusCode/100 == 2 {
		return nil
	}
	return &Answered{Status: res.StatusCode, Message: string(bytes.TrimSpace(answer)),
		Final: FinalAnswer(res.StatusCode, waited)}
}

// Refused is an item a service will never take, and its reason.
type Refused[T any] struct {
	Item T
	Err  error
}

// Delivery is what became of a batch.
type Delivery[T any] struct {
	Delivered []T
	Refused   []Refused[T] // to be set aside, for somebody to look at
	Waiting   []T          // to be sent again later
	Err       error        // why something waits
}

// Deliver sends a batch in one call. When the service refuses the batch for good, every item is sent alone, so that
// only the ones it refuses are set aside and not the good ones next to them. separately sends each item alone from the
// start: for a batch that keeps failing, which one bad item can cause (a 5xx, or no answer in time); the others then go
// through. Is it the item or the service? After two failures in a row the last item is sent: if that fails too, it is the
// service, and the pass ends. It also ends, at once, when the service cannot be connected to, refuses the token or asks
// for fewer calls, and after maxBad failures. What was not delivered waits.
func Deliver[T any](items []T, separately bool, send func([]T) error) Delivery[T] {
	var out Delivery[T]
	if len(items) == 0 {
		return out
	}
	if !separately || len(items) == 1 {
		err := send(items)
		var answered *Answered
		switch {
		case err == nil:
			out.Delivered = items
			return out
		case !errors.As(err, &answered) || !answered.Final:
			out.Waiting, out.Err = items, err
			return out
		case len(items) == 1:
			out.Refused = []Refused[T]{{items[0], err}}
			return out
		}
	}
	// each: sends one item alone, and says whether the pass may go on after it.
	inARow, bad := 0, 0
	each := func(i int) bool {
		one := items[i : i+1]
		err := send(one)
		var answered *Answered
		switch {
		case err == nil:
			out.Delivered = append(out.Delivered, one...)
			inARow = 0
			return true
		case errors.As(err, &answered) && answered.Final:
			out.Refused = append(out.Refused, Refused[T]{items[i], err})
			inARow = 0
			return true
		}
		out.Waiting = append(out.Waiting, one...)
		if out.Err == nil {
			out.Err = err
		}
		inARow++
		bad++
		return perhapsTheItem(err)
	}
	last := len(items)
	for i := 0; i < last; i++ {
		goOn := each(i)
		if goOn && inARow == 2 && i+1 < last {
			last-- // the last item tells whether the service takes anything at all
			goOn = each(last) && inARow == 0
		}
		if !goOn || bad >= maxBad {
			out.Waiting = append(out.Waiting, items[i+1:last]...)
			return out
		}
	}
	return out
}

// maxBad: failures in one pass after which the rest waits for the next one.
const maxBad = 10

// perhapsTheItem: can this failure be about the item that was sent (it takes the service too long, or trips it)? Not
// when there was no connection at all, nor when the answer is about the caller: the next item would fare no better.
func perhapsTheItem(err error) bool {
	var answered *Answered
	if errors.As(err, &answered) {
		return answered.Status >= 500 || answered.Status == http.StatusRequestTimeout
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) && netErr.Op == "dial" {
		return false
	}
	return !errors.Is(err, context.Canceled)
}
