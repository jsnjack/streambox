package renderer

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// UPnP AVTransport error codes that Play handles.
const (
	errTransitionNotAvailable = 701
	errIllegalMIME            = 714
	errResourceNotFound       = 716
	errTransportLocked        = 705
	errActionNotAuthorized    = 606
	errSeekModeNotSupported   = 710
	errInvalidArgs            = 402
	errActionFailed           = 501
	errArgumentValueInvalid   = 600
)

const soapLimit = 64 << 10

// Error is a UPnP error from a TV.
type Error struct {
	Code        int
	Description string
}

func (e *Error) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("TV error %d: %s", e.Code, e.Description)
	}
	return fmt.Sprintf("TV error %d", e.Code)
}

// code returns the UPnP error code in err, or 0.
func code(err error) int {
	var upnp *Error
	if errors.As(err, &upnp) {
		return upnp.Code
	}
	return 0
}

// ErrNotAllowed means the TV refused or ignored the command while it asks
// whether to allow this device.
var ErrNotAllowed = errors.New("the TV did not accept the command")

// Controller sends commands to TVs.
type Controller struct {
	// Client sends SOAP requests; nil uses a 10-second timeout.
	Client *http.Client
	// Wait is how long Play waits between retries; tests set it short.
	Wait time.Duration
}

func (c *Controller) client() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (c *Controller) wait() time.Duration {
	if c.Wait > 0 {
		return c.Wait
	}
	return 500 * time.Millisecond
}

// call sends one SOAP action and returns the reply's arguments.
func (c *Controller) call(ctx context.Context, controlURL, service, action string, args [][2]string) (map[string]string, error) {
	var body bytes.Buffer
	body.WriteString(`<?xml version="1.0" encoding="utf-8"?>` +
		`<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&body, `<u:%s xmlns:u="%s">`, action, service)
	for _, arg := range args {
		fmt.Fprintf(&body, "<%s>%s</%s>", arg[0], escape(arg[1]), arg[0])
	}
	fmt.Fprintf(&body, `</u:%s></s:Body></s:Envelope>`, action)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL, &body)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	request.Header.Set("SOAPACTION", `"`+service+"#"+action+`"`)
	response, err := c.client().Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, soapLimit))
	if err != nil {
		return nil, fmt.Errorf("read %s reply: %w", action, err)
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, ErrNotAllowed
	case response.StatusCode != http.StatusOK:
		if upnp := parseFault(data); upnp != nil {
			if upnp.Code == errActionNotAuthorized {
				return nil, ErrNotAllowed
			}
			return nil, upnp
		}
		return nil, fmt.Errorf("%s answered %s", action, response.Status)
	}
	return parseArgs(data, action+"Response"), nil
}

// parseFault returns the UPnP error in a SOAP fault, or nil.
func parseFault(data []byte) *Error {
	var fault struct {
		Code        int    `xml:"Body>Fault>detail>UPnPError>errorCode"`
		Description string `xml:"Body>Fault>detail>UPnPError>errorDescription"`
	}
	if err := xml.Unmarshal(data, &fault); err != nil || fault.Code == 0 {
		return nil
	}
	return &Error{Code: fault.Code, Description: strings.TrimSpace(fault.Description)}
}

// parseArgs returns the child elements of the named element as a map.
func parseArgs(data []byte, element string) map[string]string {
	args := make(map[string]string)
	decoder := xml.NewDecoder(bytes.NewReader(data))
	depth, inside := 0, false
	var name string
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			return args
		}
		switch t := token.(type) {
		case xml.StartElement:
			depth++
			if !inside && t.Name.Local == element {
				inside, depth = true, 0
			} else if inside && depth == 1 {
				name = t.Name.Local
				text.Reset()
			}
		case xml.CharData:
			if inside && depth == 1 {
				text.Write(t)
			}
		case xml.EndElement:
			if inside && depth == 1 {
				args[name] = text.String()
			}
			if inside && depth == 0 {
				return args
			}
			depth--
		}
	}
}

// escape writes XML text with the five named entities only: Samsung TVs
// reject numeric character references.
func escape(text string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(text)
}

// Media is a video to play on a TV.
type Media struct {
	URL      string
	Title    string
	MIMEType string
	// Metadata is a DIDL-Lite document describing the video, as the
	// server's Browse returns it. Samsung TVs need it.
	Metadata string
	// Duration is the video's length in seconds, 0 when unknown. API.Hold
	// works out the buffer from it.
	Duration float64
	// Note tells the person who pressed Play something they should know,
	// such as why the TV gets a converted stream. Not sent to the TV.
	Note string
}

// Play loads media on the TV and starts it. For Samsung TVs it retries a
// refused MIME type (error 714) with video/x-mkv for Matroska, then with
// no metadata, and it stops a TV that is busy (705) before trying again.
func (c *Controller) Play(ctx context.Context, device Device, media Media) error {
	attempts := []string{media.Metadata}
	if strings.Contains(media.MIMEType, "matroska") {
		attempts = append(attempts, strings.ReplaceAll(media.Metadata, media.MIMEType, "video/x-mkv"))
	}
	attempts = append(attempts, "")
	var err error
	for _, metadata := range attempts {
		err = c.setURI(ctx, device, media.URL, metadata)
		if code(err) == errTransportLocked || code(err) == errTransitionNotAvailable {
			_ = c.Stop(ctx, device)
			err = c.setURI(ctx, device, media.URL, metadata)
		}
		if err == nil || !refusedDescription(err) {
			break
		}
	}
	if err != nil {
		return err
	}
	// A TV may not be ready to play right after loading.
	for try := 0; ; try++ {
		err = c.action(ctx, device, "Play", [2]string{"Speed", "1"})
		if err == nil || try >= 5 || code(err) != errTransitionNotAvailable {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.wait()):
		}
	}
}

// refusedDescription reports whether a TV's error may go away with
// another description of the same video: a refused MIME type, or
// arguments or an action it could not handle.
func refusedDescription(err error) bool {
	switch code(err) {
	case errIllegalMIME, errInvalidArgs, errActionFailed, errArgumentValueInvalid:
		return true
	}
	return false
}

func (c *Controller) setURI(ctx context.Context, device Device, uri, metadata string) error {
	_, err := c.call(ctx, device.AVTransport, avTransportType, "SetAVTransportURI",
		[][2]string{{"InstanceID", "0"}, {"CurrentURI", uri}, {"CurrentURIMetaData", metadata}})
	return err
}

func (c *Controller) action(ctx context.Context, device Device, action string, extra ...[2]string) error {
	args := append([][2]string{{"InstanceID", "0"}}, extra...)
	_, err := c.call(ctx, device.AVTransport, avTransportType, action, args)
	return err
}

// Resume continues playback after Pause.
func (c *Controller) Resume(ctx context.Context, device Device) error {
	return c.action(ctx, device, "Play", [2]string{"Speed", "1"})
}

// Pause pauses playback.
func (c *Controller) Pause(ctx context.Context, device Device) error {
	return c.action(ctx, device, "Pause")
}

// Stop stops playback.
func (c *Controller) Stop(ctx context.Context, device Device) error {
	return c.action(ctx, device, "Stop")
}

// Seek moves playback to position, as a time from the start of the video.
func (c *Controller) Seek(ctx context.Context, device Device, position time.Duration) error {
	target := clock(position)
	err := c.action(ctx, device, "Seek", [2]string{"Unit", "REL_TIME"}, [2]string{"Target", target})
	if code(err) == errSeekModeNotSupported {
		err = c.action(ctx, device, "Seek", [2]string{"Unit", "ABS_TIME"}, [2]string{"Target", target})
	}
	return err
}

// Status is what a TV is doing.
type Status struct {
	State    string        // PLAYING, PAUSED_PLAYBACK, STOPPED, TRANSITIONING, NO_MEDIA_PRESENT
	URI      string        // the loaded video
	Position time.Duration // from the start of the video
	Duration time.Duration // 0 when the TV does not know
}

// Status asks the TV for its transport state and position.
func (c *Controller) Status(ctx context.Context, device Device) (Status, error) {
	transport, err := c.call(ctx, device.AVTransport, avTransportType, "GetTransportInfo", [][2]string{{"InstanceID", "0"}})
	if err != nil {
		return Status{}, err
	}
	status := Status{State: transport["CurrentTransportState"]}
	position, err := c.call(ctx, device.AVTransport, avTransportType, "GetPositionInfo", [][2]string{{"InstanceID", "0"}})
	if err != nil {
		return status, nil // the state alone is still useful
	}
	status.URI = position["TrackURI"]
	status.Position = parseClock(position["RelTime"])
	status.Duration = parseClock(position["TrackDuration"])
	return status, nil
}

// Volume returns the TV's volume, 0 to 100.
func (c *Controller) Volume(ctx context.Context, device Device) (int, error) {
	if device.RenderingControl == "" {
		return 0, errors.New("the TV has no volume control")
	}
	reply, err := c.call(ctx, device.RenderingControl, renderingType, "GetVolume", [][2]string{{"InstanceID", "0"}, {"Channel", "Master"}})
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(reply["CurrentVolume"]))
}

// SetVolume sets the TV's volume, 0 to 100.
func (c *Controller) SetVolume(ctx context.Context, device Device, volume int) error {
	if device.RenderingControl == "" {
		return errors.New("the TV has no volume control")
	}
	volume = max(0, min(100, volume))
	_, err := c.call(ctx, device.RenderingControl, renderingType, "SetVolume",
		[][2]string{{"InstanceID", "0"}, {"Channel", "Master"}, {"DesiredVolume", strconv.Itoa(volume)}})
	return err
}

// clock formats a duration as H:MM:SS.
func clock(d time.Duration) string {
	seconds := int(max(0, d.Seconds()))
	return fmt.Sprintf("%d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

// parseClock reads H:MM:SS with optional fractions; anything else is 0.
func parseClock(text string) time.Duration {
	parts := strings.Split(strings.TrimSpace(text), ":")
	if len(parts) != 3 {
		return 0
	}
	var total float64
	for _, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil || value < 0 {
			return 0
		}
		total = total*60 + value
	}
	return time.Duration(total * float64(time.Second))
}
