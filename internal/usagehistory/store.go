package usagehistory

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	filePrefix      = "usage-history-"
	fileSuffix      = ".jsonl"
	maxSegmentBytes = 4 << 20
	segmentsPerCap  = 8

	defaultQueryRecords = 1000
	// MaxQueryRecords bounds the records of one page.
	MaxQueryRecords = 5000
	// maxQueryScan bounds the log bytes one page reads.
	maxQueryScan = 8 << 20
)

var errStoreClosed = errors.New("usage history: the log is closed")

// Query selects records of the log. Zero fields select everything.
type Query struct {
	Since time.Time
	Until time.Time
	Login string
	Kinds []string
	After uint64 // only records with a higher sequence number
	Limit int
}

func (q Query) matches(rec Record) bool {
	if rec.Seq <= q.After || (!q.Since.IsZero() && rec.At.Before(q.Since)) || (!q.Until.IsZero() && !rec.At.Before(q.Until)) {
		return false
	}
	if q.Login != "" && !strings.EqualFold(q.Login, rec.Login) && q.Login != rec.Auth {
		return false
	}
	if len(q.Kinds) == 0 {
		return true
	}
	for _, kind := range q.Kinds {
		if kind == rec.Kind {
			return true
		}
	}
	return false
}

// Page is one bounded answer, oldest record first. With Truncated set, more follow
// Next; without it, Next is the end of the log.
type Page struct {
	Log       string   `json:"log"`
	Records   []Record `json:"records"`
	Next      uint64   `json:"next"`
	LastSeq   uint64   `json:"last_seq"`
	Truncated bool     `json:"truncated"`
	Bytes     int64    `json:"bytes"`
	MaxBytes  int64    `json:"max_bytes"`
}

type segment struct {
	path            string
	first, last     uint64
	firstAt, lastAt time.Time
	size            int64
	sealed          bool // holds the leftover of a failed write: take no more
}

func (s *segment) note(rec Record) {
	s.last = max(s.last, rec.Seq)
	if s.firstAt.IsZero() || rec.At.Before(s.firstAt) {
		s.firstAt = rec.At
	}
	if rec.At.After(s.lastAt) {
		s.lastAt = rec.At
	}
}

// store is the log: JSON lines in numbered segments. Whole segments are deleted,
// oldest first, before a write could take the total past maxBytes. The log's ID and
// each segment's first sequence number are in its file name.
type store struct {
	mu           sync.Mutex
	dir, id      string
	maxBytes     int64
	segmentBytes int64
	segments     []*segment
	total        int64
	lastSeq      uint64
	file         *os.File // the last segment, open for appending; nil starts a new one
	closed       bool
}

// openStore opens or creates the log in dir and hands every kept record to replay.
func openStore(dir string, maxBytes int64, replay func(Record)) (*store, error) {
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		return nil, fmt.Errorf("create usage history directory: %w", errMkdir)
	}
	s := &store{dir: dir, maxBytes: maxBytes, segmentBytes: min(maxSegmentBytes, maxBytes/segmentsPerCap)}
	entries, errRead := os.ReadDir(dir)
	if errRead != nil {
		return nil, fmt.Errorf("list usage history directory: %w", errRead)
	}
	for _, entry := range entries {
		id, first, isSegment := parseSegmentName(entry.Name())
		if !isSegment || !entry.Type().IsRegular() {
			continue
		}
		info, errInfo := entry.Info()
		if errInfo != nil {
			return nil, fmt.Errorf("stat usage history segment: %w", errInfo)
		}
		s.segments = append(s.segments, &segment{path: filepath.Join(dir, entry.Name()), first: first, last: first - 1, size: info.Size()})
		s.total += info.Size()
		if first > s.lastSeq {
			s.id, s.lastSeq = id, first-1
		}
	}
	sort.Slice(s.segments, func(i, j int) bool { return s.segments[i].first < s.segments[j].first })
	for i, seg := range s.segments {
		if errLoad := s.load(seg, i == len(s.segments)-1, replay); errLoad != nil {
			return nil, errLoad
		}
	}
	if errTrim := s.trim(0); errTrim != nil { // the cap may be lower than last time
		return nil, errTrim
	}
	if s.id == "" {
		var raw [6]byte
		if _, errRand := rand.Read(raw[:]); errRand != nil {
			return nil, fmt.Errorf("create usage history log ID: %w", errRand)
		}
		s.id = hex.EncodeToString(raw[:])
	}
	return s, nil
}

func segmentName(id string, first uint64) string {
	return fmt.Sprintf("%s%s-%012d%s", filePrefix, id, first, fileSuffix)
}

func parseSegmentName(name string) (string, uint64, bool) {
	rest, isPrefixed := strings.CutPrefix(name, filePrefix)
	rest, isSuffixed := strings.CutSuffix(rest, fileSuffix)
	id, raw, isSplit := strings.Cut(rest, "-")
	first, errParse := strconv.ParseUint(raw, 10, 64)
	return id, first, isPrefixed && isSuffixed && isSplit && id != "" && errParse == nil && first > 0
}

// load replays a segment. In the last one it first cuts a torn last line and the
// events of a poll whose reading did not reach the disk: the next poll finds them again.
func (s *store) load(seg *segment, last bool, replay func(Record)) error {
	data, errRead := os.ReadFile(seg.path)
	if errRead != nil {
		return fmt.Errorf("read usage history segment: %w", errRead)
	}
	records, keep := decodeLines(data)
	if last {
		for len(records) > 0 && (records[len(records)-1].rec.Kind == KindReset || records[len(records)-1].rec.Kind == KindLimit) {
			keep = records[len(records)-1].start
			records = records[:len(records)-1]
		}
		if keep < len(data) {
			if errTruncate := os.Truncate(seg.path, int64(keep)); errTruncate != nil {
				return fmt.Errorf("repair usage history segment: %w", errTruncate)
			}
			s.total -= seg.size - int64(keep)
			seg.size = int64(keep)
			log.Warnf("usage history: dropped %d bytes of an unfinished write", len(data)-keep)
		}
	}
	for _, line := range records {
		seg.note(line.rec)
		s.lastSeq = max(s.lastSeq, line.rec.Seq)
		if replay != nil {
			replay(line.rec)
		}
	}
	return nil
}

type decodedLine struct {
	rec   Record
	start int
}

// decodeLines returns the valid records and the offset after the last whole line.
func decodeLines(data []byte) ([]decodedLine, int) {
	var out []decodedLine
	offset := 0
	for {
		end := bytes.IndexByte(data[offset:], '\n')
		if end < 0 {
			return out, offset
		}
		var rec Record
		if errDecode := json.Unmarshal(data[offset:offset+end], &rec); errDecode == nil && rec.Seq > 0 && rec.Kind != "" {
			out = append(out, decodedLine{rec: rec, start: offset})
		}
		offset += end + 1
	}
}

// append writes one poll's records of a login in a single write and numbers them.
// Either all of them are in the log afterwards or none is.
func (s *store) append(records []Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errStoreClosed
	}
	var buf bytes.Buffer
	for i := range records {
		records[i].Seq = s.lastSeq + uint64(i) + 1
		line, errEncode := json.Marshal(records[i])
		if errEncode != nil {
			return fmt.Errorf("encode usage history record: %w", errEncode)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	size := int64(buf.Len())
	if size == 0 {
		return nil
	}
	if size > s.maxBytes {
		return errors.New("usage history: the records are larger than the size cap")
	}
	if errTrim := s.trim(size); errTrim != nil {
		return errTrim
	}
	seg, errSegment := s.writable(size)
	if errSegment != nil {
		return errSegment
	}
	if _, errWrite := s.file.Write(buf.Bytes()); errWrite != nil {
		return errors.Join(fmt.Errorf("write usage history: %w", errWrite), s.undo(seg))
	}
	if errSync := s.file.Sync(); errSync != nil {
		return errors.Join(fmt.Errorf("sync usage history: %w", errSync), s.undo(seg))
	}
	seg.size += size
	s.total += size
	for _, rec := range records {
		seg.note(rec)
	}
	s.lastSeq += uint64(len(records))
	return nil
}

// trim deletes the oldest segments until extra more bytes fit under the cap.
func (s *store) trim(extra int64) error {
	for len(s.segments) > 0 && s.total+extra > s.maxBytes {
		if len(s.segments) == 1 {
			if errClose := s.closeFile(); errClose != nil {
				log.Warnf("usage history: close segment: %v", errClose)
			}
		}
		oldest := s.segments[0]
		if errRemove := os.Remove(oldest.path); errRemove != nil && !errors.Is(errRemove, fs.ErrNotExist) {
			return fmt.Errorf("delete old usage history: %w", errRemove)
		}
		s.segments = s.segments[1:]
		s.total -= oldest.size
	}
	return nil
}

// writable returns the last segment with its file open, or starts a new one when it
// is full.
func (s *store) writable(size int64) (*segment, error) {
	if n := len(s.segments); n > 0 {
		seg := s.segments[n-1]
		if !seg.sealed && (seg.size+size <= s.segmentBytes || seg.size == 0) {
			if s.file != nil {
				return seg, nil
			}
			file, errOpen := os.OpenFile(seg.path, os.O_WRONLY|os.O_APPEND, 0o600)
			if errOpen == nil {
				s.file = file
				return seg, nil
			}
			if !errors.Is(errOpen, fs.ErrNotExist) {
				return nil, fmt.Errorf("open usage history segment: %w", errOpen)
			}
		}
	}
	if errClose := s.closeFile(); errClose != nil {
		log.Warnf("usage history: close segment: %v", errClose)
	}
	// Someone may have emptied the directory while the log was open.
	if errMkdir := os.MkdirAll(s.dir, 0o700); errMkdir != nil {
		return nil, fmt.Errorf("create usage history directory: %w", errMkdir)
	}
	seg := &segment{path: filepath.Join(s.dir, segmentName(s.id, s.lastSeq+1)), first: s.lastSeq + 1, last: s.lastSeq}
	file, errCreate := os.OpenFile(seg.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
	if errCreate != nil {
		return nil, fmt.Errorf("create usage history segment: %w", errCreate)
	}
	s.file = file
	if n := len(s.segments); n > 0 && s.segments[n-1].path == seg.path {
		s.total -= s.segments[n-1].size
		s.segments = s.segments[:n-1]
	}
	s.segments = append(s.segments, seg)
	return seg, nil
}

// undo cuts a failed write off again. When even that fails, the leftover counts
// against the cap and the next write starts a new segment.
func (s *store) undo(seg *segment) error {
	errTruncate := s.file.Truncate(seg.size)
	if errTruncate == nil {
		return nil
	}
	if info, errStat := s.file.Stat(); errStat == nil {
		s.total += info.Size() - seg.size
		seg.size = info.Size()
	}
	seg.sealed = true
	return errors.Join(fmt.Errorf("undo usage history write: %w", errTruncate), s.closeFile())
}

func (s *store) closeFile() error {
	if s.file == nil {
		return nil
	}
	file := s.file
	s.file = nil
	return file.Close()
}

func (s *store) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return s.closeFile()
}

// query reads one page. It holds the lock only to copy the segment list, so a slow
// reader never delays a write.
func (s *store) query(q Query) (Page, error) {
	if q.Limit <= 0 {
		q.Limit = defaultQueryRecords
	}
	q.Limit = min(q.Limit, MaxQueryRecords)
	s.mu.Lock()
	page := Page{Log: s.id, Records: []Record{}, LastSeq: s.lastSeq, Bytes: s.total, MaxBytes: s.maxBytes}
	segments := make([]segment, 0, len(s.segments))
	for _, seg := range s.segments {
		segments = append(segments, *seg)
	}
	s.mu.Unlock()

	page.Next = q.After
	scanned := int64(0)
	for _, seg := range segments {
		if seg.last <= q.After || seg.last < seg.first ||
			(!q.Since.IsZero() && seg.lastAt.Before(q.Since)) || (!q.Until.IsZero() && !seg.firstAt.Before(q.Until)) {
			continue
		}
		if scanned > 0 && scanned+seg.size > maxQueryScan {
			page.Truncated = true
			return page, nil
		}
		scanned += seg.size
		data, errRead := readPrefix(seg.path, seg.size)
		if errors.Is(errRead, fs.ErrNotExist) {
			continue // the cap deleted it meanwhile
		}
		if errRead != nil {
			return Page{}, errRead
		}
		lines, _ := decodeLines(data)
		for _, line := range lines {
			if line.rec.Seq > q.After && len(page.Records) == q.Limit {
				page.Truncated = true
				return page, nil
			}
			if q.matches(line.rec) {
				page.Records = append(page.Records, line.rec)
			}
			page.Next = max(page.Next, line.rec.Seq)
		}
	}
	page.Next = max(page.Next, page.LastSeq)
	return page, nil
}

func readPrefix(path string, size int64) (data []byte, err error) {
	file, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, fmt.Errorf("open usage history segment: %w", errOpen)
	}
	defer func() {
		if errClose := file.Close(); errClose != nil && err == nil {
			err = fmt.Errorf("close usage history segment: %w", errClose)
		}
	}()
	data, errRead := io.ReadAll(io.LimitReader(file, size))
	if errRead != nil {
		return nil, fmt.Errorf("read usage history segment: %w", errRead)
	}
	return data, nil
}
