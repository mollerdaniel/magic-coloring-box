package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	ippVersionMajor = 2
	ippVersionMinor = 0
	ippOpPrintJob   = 0x0002
	ippOpGetAttrs   = 0x000B

	ippTagOperationAttrs = 0x01
	ippTagJobAttrs       = 0x02
	ippTagEndOfAttrs     = 0x03

	ippTagInteger   = 0x21
	ippTagBoolean   = 0x22
	ippTagEnum      = 0x23
	ippTagNameNoLn  = 0x42
	ippTagKeyword   = 0x44
	ippTagURI       = 0x45
	ippTagCharset   = 0x47
	ippTagNatLang   = 0x48
	ippTagMimeMedia = 0x49
)

// PrintError carries a user-friendly Swedish reason (e.g., out of paper, busy) and HTTP status.
type PrintError struct {
	HTTPStatus int
	Reason     string
	Message    string
}

func (e *PrintError) Error() string {
	return e.Message
}

// IPPPrinter prints images directly to an AirPrint / IPP Everywhere printer using PWG Raster (sgray_8).
type IPPPrinter struct {
	Endpoint    string
	PrinterName string
	DryRun      bool
	ForceIPv4   bool
	HTTPClient  *http.Client
}

func (p *IPPPrinter) Print(filePath string, copies int) error {
	if copies < 1 {
		copies = 1
	}
	if _, err := os.Stat(filePath); err != nil {
		return fmt.Errorf("printable file not found: %w", err)
	}
	if p.DryRun {
		log.Printf("[DryRun][IPP] Printing %d copies of %s to %s (%s)", copies, filePath, p.PrinterName, p.Endpoint)
		return nil
	}

	endpoint := strings.TrimSpace(p.Endpoint)
	if endpoint == "" {
		discovered, err := discoverIPPPrinter(p.PrinterName, 2500*time.Millisecond)
		if err != nil {
			return fmt.Errorf("airprint discovery failed: %w", err)
		}
		endpoint = discovered
		p.Endpoint = discovered
	}

	client := p.HTTPClient
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		if p.ForceIPv4 {
			dialer := &net.Dialer{Timeout: 10 * time.Second}
			tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialer.DialContext(ctx, "tcp4", addr)
			}
		}
		client = &http.Client{Timeout: 45 * time.Second, Transport: tr}
	}

	ippURI := httpToIPPURI(endpoint)
	if err := p.checkPrinterReady(client, endpoint, ippURI); err != nil {
		return err
	}

	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open image for printing: %w", err)
	}
	defer f.Close()

	srcImg, _, err := image.Decode(f)
	if err != nil {
		return fmt.Errorf("decode image for printing: %w", err)
	}

	pwgData := encodePWGRasterA4(srcImg)
	jobName := "Olivia och Nils - " + filepath.Base(filePath)
	reqBody := buildIPPPrintJobRequest(ippURI, jobName, "image/pwg-raster", copies, pwgData)

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return fmt.Errorf("create IPP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/ipp")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("IPP request to %s failed: %w", endpoint, err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("IPP HTTP error (%d): %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	statusCode, statusMsg := parseIPPResponseStatus(respBytes)
	if statusCode >= 0x0100 {
		if statusMsg != "" {
			return fmt.Errorf("IPP printer error (0x%04x): %s", statusCode, statusMsg)
		}
		return fmt.Errorf("IPP printer error (0x%04x)", statusCode)
	}
	return nil
}

func httpToIPPURI(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint
	}
	if u.Scheme == "https" {
		u.Scheme = "ipps"
	} else {
		u.Scheme = "ipp"
	}
	return u.String()
}

func buildIPPGetAttributesRequest(printerURI string) []byte {
	var buf bytes.Buffer
	buf.WriteByte(ippVersionMajor)
	buf.WriteByte(ippVersionMinor)
	_ = binary.Write(&buf, binary.BigEndian, uint16(ippOpGetAttrs))
	_ = binary.Write(&buf, binary.BigEndian, uint32(1))

	buf.WriteByte(ippTagOperationAttrs)
	writeIPPAttr(&buf, ippTagCharset, "attributes-charset", "utf-8")
	writeIPPAttr(&buf, ippTagNatLang, "attributes-natural-language", "en")
	writeIPPAttr(&buf, ippTagURI, "printer-uri", printerURI)
	writeIPPAttr(&buf, ippTagKeyword, "requested-attributes", "printer-state")
	writeIPPAttr(&buf, ippTagKeyword, "", "printer-state-reasons")
	writeIPPAttr(&buf, ippTagKeyword, "", "queued-job-count")
	writeIPPAttr(&buf, ippTagKeyword, "", "printer-is-accepting-jobs")
	buf.WriteByte(ippTagEndOfAttrs)
	return buf.Bytes()
}

type ippPrinterStatus struct {
	state         int32
	hasState      bool
	queuedJobs    int32
	acceptingJobs bool
	hasAccepting  bool
	reasons       []string
}

func (p *IPPPrinter) checkPrinterReady(client *http.Client, endpoint, ippURI string) error {
	reqBody := buildIPPGetAttributesRequest(ippURI)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/ipp")

	resp, err := client.Do(req)
	if err != nil {
		return &PrintError{
			HTTPStatus: http.StatusServiceUnavailable,
			Reason:     "offline",
			Message:    "Skrivaren svarar inte — kolla att den är påslagen! 🔌",
		}
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || len(raw) < 9 {
		return nil
	}
	st := parseIPPPrinterAttributes(raw)

	for _, r := range st.reasons {
		lr := strings.ToLower(r)
		switch {
		case strings.Contains(lr, "media-empty") || strings.Contains(lr, "media-needed"):
			return &PrintError{
				HTTPStatus: http.StatusConflict,
				Reason:     "media-empty",
				Message:    "Pappret är slut i skrivaren! Fyll på papper först 📄",
			}
		case strings.Contains(lr, "door-open") || strings.Contains(lr, "cover-open") || strings.Contains(lr, "interlock-open"):
			return &PrintError{
				HTTPStatus: http.StatusConflict,
				Reason:     "door-open",
				Message:    "Skrivarens lucka är öppen! Stäng den först 🛠️",
			}
		case strings.Contains(lr, "media-jam"):
			return &PrintError{
				HTTPStatus: http.StatusConflict,
				Reason:     "media-jam",
				Message:    "Papperstrassel i skrivaren! Kolla pappret först 📄",
			}
		case strings.Contains(lr, "toner-empty") || strings.Contains(lr, "marker-supply-empty"):
			return &PrintError{
				HTTPStatus: http.StatusConflict,
				Reason:     "toner-empty",
				Message:    "Tonern verkar vara slut i skrivaren! 🖤",
			}
		}
	}

	if st.queuedJobs > 0 || (st.hasState && st.state == 4) {
		return &PrintError{
			HTTPStatus: http.StatusConflict,
			Reason:     "busy",
			Message:    "Skrivaren skriver redan ut en bild! Vänta lite 🖨️",
		}
	}
	if (st.hasState && st.state == 5) || (st.hasAccepting && !st.acceptingJobs) {
		return &PrintError{
			HTTPStatus: http.StatusConflict,
			Reason:     "stopped",
			Message:    "Skrivaren är pausad eller inte redo just nu 🛠️",
		}
	}
	return nil
}

func parseIPPPrinterAttributes(raw []byte) ippPrinterStatus {
	var st ippPrinterStatus
	st.acceptingJobs = true
	if len(raw) < 9 {
		return st
	}
	pos := 8
	lastName := ""
	for pos < len(raw) {
		tag := raw[pos]
		pos++
		if tag == ippTagEndOfAttrs {
			break
		}
		if tag < 0x10 {
			lastName = ""
			continue
		}
		if pos+2 > len(raw) {
			break
		}
		nameLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		pos += 2
		if pos+nameLen+2 > len(raw) {
			break
		}
		name := string(raw[pos : pos+nameLen])
		pos += nameLen
		if name != "" {
			lastName = name
		}
		valLen := int(binary.BigEndian.Uint16(raw[pos : pos+2]))
		pos += 2
		if pos+valLen > len(raw) {
			break
		}
		val := raw[pos : pos+valLen]
		pos += valLen

		switch lastName {
		case "printer-state":
			if (tag == ippTagEnum || tag == ippTagInteger) && len(val) == 4 {
				st.state = int32(binary.BigEndian.Uint32(val))
				st.hasState = true
			}
		case "queued-job-count":
			if tag == ippTagInteger && len(val) == 4 {
				st.queuedJobs = int32(binary.BigEndian.Uint32(val))
			}
		case "printer-is-accepting-jobs":
			if tag == ippTagBoolean && len(val) == 1 {
				st.acceptingJobs = val[0] != 0
				st.hasAccepting = true
			}
		case "printer-state-reasons":
			st.reasons = append(st.reasons, string(val))
		}
	}
	return st
}

func buildIPPPrintJobRequest(printerURI, jobName, docFormat string, copies int, docBytes []byte) []byte {
	var buf bytes.Buffer
	buf.WriteByte(ippVersionMajor)
	buf.WriteByte(ippVersionMinor)
	_ = binary.Write(&buf, binary.BigEndian, uint16(ippOpPrintJob))
	_ = binary.Write(&buf, binary.BigEndian, uint32(1))

	// Operation attributes
	buf.WriteByte(ippTagOperationAttrs)
	writeIPPAttr(&buf, ippTagCharset, "attributes-charset", "utf-8")
	writeIPPAttr(&buf, ippTagNatLang, "attributes-natural-language", "en")
	writeIPPAttr(&buf, ippTagURI, "printer-uri", printerURI)
	writeIPPAttr(&buf, ippTagNameNoLn, "requesting-user-name", "trollfabriken")
	writeIPPAttr(&buf, ippTagNameNoLn, "job-name", jobName)
	writeIPPAttr(&buf, ippTagMimeMedia, "document-format", docFormat)

	// Job template attributes
	buf.WriteByte(ippTagJobAttrs)
	writeIPPIntAttr(&buf, "copies", int32(copies))
	writeIPPAttr(&buf, ippTagKeyword, "media", "iso_a4_210x297mm")

	buf.WriteByte(ippTagEndOfAttrs)
	buf.Write(docBytes)
	return buf.Bytes()
}

func writeIPPAttr(buf *bytes.Buffer, tag byte, name, val string) {
	buf.WriteByte(tag)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(name)))
	buf.WriteString(name)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(val)))
	buf.WriteString(val)
}

func writeIPPIntAttr(buf *bytes.Buffer, name string, val int32) {
	buf.WriteByte(ippTagInteger)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(name)))
	buf.WriteString(name)
	_ = binary.Write(buf, binary.BigEndian, uint16(4))
	_ = binary.Write(buf, binary.BigEndian, val)
}

func parseIPPResponseStatus(raw []byte) (uint16, string) {
	if len(raw) < 8 {
		return 0x0500, "truncated IPP response"
	}
	status := binary.BigEndian.Uint16(raw[2:4])
	idx := bytes.Index(raw, []byte("status-message"))
	if idx > 0 && idx+14+2 < len(raw) {
		valLen := int(binary.BigEndian.Uint16(raw[idx+14 : idx+16]))
		start := idx + 16
		if valLen > 0 && start+valLen <= len(raw) {
			return status, string(raw[start : start+valLen])
		}
	}
	return status, ""
}

// encodePWGRasterA4 renders srcImg centered onto an A4 300-DPI grayscale canvas (2480x3508)
// and encodes it as PWG Raster (PWG 5102.4) sgray_8 with PackBits compression.
func encodePWGRasterA4(srcImg image.Image) []byte {
	const (
		dpi       = 300
		pageW     = 2480 // 210mm @ 300 DPI
		pageH     = 3508 // 297mm @ 300 DPI
		marginPx  = 118  // ~10mm clean margin on all sides
		drawMaxW  = pageW - marginPx*2
		drawMaxH  = pageH - marginPx*2
	)

	sb := srcImg.Bounds()
	srcW := sb.Dx()
	srcH := sb.Dy()

	// Fit image proportionally inside printable area
	scaleX := float64(drawMaxW) / float64(srcW)
	scaleY := float64(drawMaxH) / float64(srcH)
	scale := scaleX
	if scaleY < scale {
		scale = scaleY
	}
	dstW := int(float64(srcW) * scale)
	dstH := int(float64(srcH) * scale)
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	offX := (pageW - dstW) / 2
	offY := (pageH - dstH) / 2

	var out bytes.Buffer
	out.Grow(256 * 1024)

	// PWG Raster Sync Word
	out.WriteString("RaS2")

	// 1796-byte PWG Raster Page Header (all big-endian)
	var hdr [1796]byte
	copy(hdr[0:64], "PwgRaster")
	copy(hdr[64:128], "stationery")
	copy(hdr[192:256], "auto")
	binary.BigEndian.PutUint32(hdr[276:280], dpi)       // HWResolution X
	binary.BigEndian.PutUint32(hdr[280:284], dpi)       // HWResolution Y
	binary.BigEndian.PutUint32(hdr[352:356], 595)       // PageSize X (points, A4)
	binary.BigEndian.PutUint32(hdr[356:360], 842)       // PageSize Y (points, A4)
	binary.BigEndian.PutUint32(hdr[372:376], pageW)     // Width (pixels)
	binary.BigEndian.PutUint32(hdr[376:380], pageH)     // Height (pixels)
	binary.BigEndian.PutUint32(hdr[384:388], 8)         // BitsPerColor
	binary.BigEndian.PutUint32(hdr[388:392], 8)         // BitsPerPixel
	binary.BigEndian.PutUint32(hdr[392:396], pageW)     // BytesPerLine
	binary.BigEndian.PutUint32(hdr[396:400], 0)         // ChunkyPixels
	binary.BigEndian.PutUint32(hdr[400:404], 18)        // PWG ColorSpace: sGray (18)
	binary.BigEndian.PutUint32(hdr[420:424], 1)         // NumCopies
	binary.BigEndian.PutUint32(hdr[444:448], 1)         // NumColors
	binary.BigEndian.PutUint32(hdr[452:456], 1)         // TotalPageCount
	binary.BigEndian.PutUint32(hdr[456:460], 1)         // CrossFeedTransform
	binary.BigEndian.PutUint32(hdr[460:464], 1)         // FeedTransform
	copy(hdr[1060:1124], "iso_a4_210x297mm")            // PageSizeName
	out.Write(hdr[:])

	// Precompute source grayscale buffer for fast bilinear sampling
	graySrc := make([]uint8, srcW*srcH)
	for sy := 0; sy < srcH; sy++ {
		for sx := 0; sx < srcW; sx++ {
			g := color.GrayModel.Convert(srcImg.At(sb.Min.X+sx, sb.Min.Y+sy)).(color.Gray)
			graySrc[sy*srcW+sx] = g.Y
		}
	}

	line := make([]byte, pageW)
	prevLine := make([]byte, pageW)
	for i := range prevLine {
		prevLine[i] = 0xFF
	}
	blankWhiteLine := encodePackBitsLine(prevLine)

	repeatCount := 0
	flushLine := func(encoded []byte, isSameAsPrev bool) {
		_ = isSameAsPrev
		out.Write(encoded)
	}

	// Render scanlines with PWG Raster line-repeat optimization + PackBits
	y := 0
	for y < pageH {
		if y < offY || y >= offY+dstH {
			// Pure white margin line: emit up to 256 identical lines in one chunk
			rem := pageH - y
			if y < offY {
				rem = offY - y
			}
			for rem > 0 {
				rep := rem
				if rep > 256 {
					rep = 256
				}
				out.WriteByte(byte(rep - 1))
				out.Write(blankWhiteLine)
				y += rep
				rem -= rep
			}
			continue
		}

		// Sample image scanline
		for i := range line {
			line[i] = 0xFF
		}
		syf := (float64(y-offY) + 0.5) * float64(srcH) / float64(dstH) - 0.5
		if syf < 0 {
			syf = 0
		}
		sy0 := int(syf)
		sy1 := sy0 + 1
		if sy1 >= srcH {
			sy1 = srcH - 1
		}
		fy := syf - float64(sy0)

		for dx := 0; dx < dstW; dx++ {
			sxf := (float64(dx) + 0.5) * float64(srcW) / float64(dstW) - 0.5
			if sxf < 0 {
				sxf = 0
			}
			sx0 := int(sxf)
			sx1 := sx0 + 1
			if sx1 >= srcW {
				sx1 = srcW - 1
			}
			fx := sxf - float64(sx0)

			c00 := float64(graySrc[sy0*srcW+sx0])
			c10 := float64(graySrc[sy0*srcW+sx1])
			c01 := float64(graySrc[sy1*srcW+sx0])
			c11 := float64(graySrc[sy1*srcW+sx1])
			val := (c00*(1-fx)+c10*fx)*(1-fy) + (c01*(1-fx)+c11*fx)*fy
			if val < 0 {
				val = 0
			} else if val > 255 {
				val = 255
			}
			line[offX+dx] = uint8(val + 0.5)
		}

		encoded := encodePackBitsLine(line)
		out.WriteByte(0) // repeat count - 1 = 0 (1 line)
		flushLine(encoded, false)
		_ = repeatCount
		y++
	}

	return out.Bytes()
}

// encodePackBitsLine encodes 1-byte pixels using PWG 5102.4 PackBits compression:
//   - 0..127 (N): repeat next byte N+1 times (1..128)
//   - 129..255 (N): copy next 257-N literal bytes (2..128)
//   - 128 (0x80) is never emitted.
func encodePackBitsLine(line []byte) []byte {
	var buf bytes.Buffer
	n := len(line)
	i := 0
	for i < n {
		// Check for run of identical bytes (min 2, max 128)
		runLen := 1
		for i+runLen < n && runLen < 128 && line[i+runLen] == line[i] {
			runLen++
		}
		if runLen >= 2 {
			buf.WriteByte(byte(runLen - 1))
			buf.WriteByte(line[i])
			i += runLen
			continue
		}
		// Literal sequence of non-repeating bytes (max 128)
		litStart := i
		litLen := 0
		for i < n && litLen < 128 {
			if i+1 < n && line[i] == line[i+1] {
				break
			}
			i++
			litLen++
		}
		if litLen == 1 {
			// Single byte must be encoded as repeat count 0 (1 repetition), never literal!
			buf.WriteByte(0)
			buf.WriteByte(line[litStart])
		} else {
			buf.WriteByte(byte(257 - litLen))
			buf.Write(line[litStart : litStart+litLen])
		}
	}
	return buf.Bytes()
}

// discoverIPPPrinter sends a lightweight mDNS PTR query for _ipp._tcp.local to find an AirPrint printer on the LAN.
func discoverIPPPrinter(preferredName string, timeout time.Duration) (string, error) {
	mcastAddr, err := net.ResolveUDPAddr("udp4", "224.0.0.251:5353")
	if err != nil {
		return "", err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", err
	}
	defer conn.Close()

	// Standard DNS-SD PTR query for _ipp._tcp.local
	query := buildMDNSQuery("_ipp._tcp.local")
	if _, err := conn.WriteToUDP(query, mcastAddr); err != nil {
		return "", err
	}

	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 4096)
	var fallbackURL string
	normPref := strings.ToLower(strings.ReplaceAll(preferredName, "_", " "))

	for {
		n, src, readErr := conn.ReadFromUDP(buf)
		if readErr != nil {
			break
		}
		pktText := strings.ToLower(string(buf[:n]))
		if !strings.Contains(pktText, "_ipp") && !strings.Contains(pktText, "ipp") {
			continue
		}
		candidate := fmt.Sprintf("http://%s:631/ipp/print", src.IP.String())
		if normPref != "" && strings.Contains(pktText, normPref) {
			return candidate, nil
		}
		if fallbackURL == "" {
			fallbackURL = candidate
		}
	}
	if fallbackURL != "" {
		return fallbackURL, nil
	}
	return "", fmt.Errorf("no AirPrint (_ipp._tcp.local) printer responded within %s", timeout)
}

func buildMDNSQuery(service string) []byte {
	var buf bytes.Buffer
	// DNS Header: ID=0, Flags=0, QDCOUNT=1, ANCOUNT=0, NSCOUNT=0, ARCOUNT=0
	buf.Write([]byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	for _, label := range strings.Split(strings.TrimSuffix(service, "."), ".") {
		buf.WriteByte(byte(len(label)))
		buf.WriteString(label)
	}
	buf.WriteByte(0)
	_ = binary.Write(&buf, binary.BigEndian, uint16(12)) // QTYPE PTR
	_ = binary.Write(&buf, binary.BigEndian, uint16(1))  // QCLASS IN
	return buf.Bytes()
}
