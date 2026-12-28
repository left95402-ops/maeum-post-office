// 마음우체국. The classroom computer is the only data store.
package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed app.html
var app []byte

type Letter struct {
	Font     int    `json:"font"`
	From     int    `json:"from"`
	To       int    `json:"to"`
	Body     string `json:"body"`
	Bg       int    `json:"bg"`
	Stickers []int  `json:"stickers"`
	Status   string `json:"status"`
	Rev      int    `json:"rev"`
}
type Avatar struct {
	Kind int `json:"kind"`
	Tone int `json:"tone"`
	Mood int `json:"mood"`
	Hat  int `json:"hat"`
}

func (a Avatar) valid() bool {
	return a.Kind >= 0 && a.Kind <= 6 && a.Tone >= 0 && a.Tone < 6 && a.Mood >= 0 && a.Mood < 4 && a.Hat >= 0 && a.Hat < 6
}

type Decor struct {
	Font     int    `json:"font"`
	Avatar   Avatar `json:"avatar"`
	Caption  int    `json:"caption"`
	Frame    int    `json:"frame"`
	Stickers []int  `json:"stickers"`
}

func (v Decor) valid() bool {
	if !v.Avatar.valid() || v.Font < 0 || v.Font > 2 || v.Frame < 0 || v.Frame > 3 || v.Caption < 0 || v.Caption > 3 || len(v.Stickers) > 2 {
		return false
	}
	for _, n := range v.Stickers {
		if n < 0 || n >= 60 {
			return false
		}
	}
	return len(v.Stickers) < 2 || v.Stickers[0] != v.Stickers[1]
}

type ClassRules struct {
	Min   int `json:"min"`
	Max   int `json:"max"`
	Limit int `json:"limit"`
}

func (r ClassRules) valid() bool {
	return r.Min >= 1 && r.Max >= r.Min && r.Max <= 80 && r.Limit >= 0 && r.Limit <= 2
}
func standardRules() ClassRules { return ClassRules{50, 80, 2} }

type Data struct {
	Rules       ClassRules `json:"rules"`
	Class       string     `json:"title"`
	Names       []string   `json:"names"`
	Codes       []string   `json:"codes"`
	Themes      []int      `json:"themes"`
	Decorations []Decor    `json:"decorations"`
	Open        bool       `json:"open"`
	Letters     []Letter   `json:"letters"`
	Salt, Hash  string
}
type Request struct {
	Rules    *ClassRules `json:"rules"`
	Name     string      `json:"name"`
	Decor    *Decor      `json:"decor"`
	Act      string      `json:"act"`
	Token    string      `json:"token"`
	Password string      `json:"password"`
	Title    string      `json:"title"`
	Names    []string    `json:"names"`
	Open     bool        `json:"open"`
	Id       int         `json:"id"`
	Item     Letter      `json:"item"`
	Batch    []Letter    `json:"batch"`
}
type M = map[string]any
type fail struct {
	count int
	until time.Time
}
type Office struct {
	sync.Mutex
	data         Data
	file         string
	urls         []string
	session      string
	last         time.Time
	bad          map[string]fail
	initialNames []string
}

// Read an optional teacher-provided roster from the folder next to the binary.
// Never return it in the public page or to a non-loopback connection.
func loadInitialNames() []string {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	path := filepath.Join(filepath.Dir(exe), "class-list.txt")
	stat, err := os.Lstat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 8192 {
		return nil
	}
	buf, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(buf) {
		return nil
	}
	var names []string
	for _, line := range strings.Split(strings.TrimPrefix(string(buf), "\uFEFF"), "\n") {
		name := clean(line)
		if name == "" {
			continue
		}
		if !valid(name, 12) || strings.Contains(name, ",") || slices.Contains(names, name) {
			return nil
		}
		names = append(names, name)
	}
	if len(names) < 2 || len(names) > 40 {
		return nil
	}
	return names
}

func key(n int) string {
	const alphabet = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	b := make([]byte, n)
	rand.Read(b)
	for i, c := range b {
		b[i] = alphabet[int(c)%32]
	}
	return string(b)
}
func digest(p, salt string) string {
	b, err := pbkdf2.Key(sha256.New, p, []byte(salt), 600000, 32)
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func clean(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }), " ")
}
func valid(s string, n int) bool { return s != "" && utf8.RuneCountInString(s) <= n }
func clone[T any](x T) T         { b, _ := json.Marshal(x); var t T; json.Unmarshal(b, &t); return t }
func (o *Office) commit(d Data) error {
	b, e := json.Marshal(d)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(o.file), ".post-*.tmp")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = os.Rename(f.Name(), o.file); e == nil {
		o.data = d
	}
	return e
}
func (o *Office) state() M {
	d := o.data
	return M{"names": d.Names, "codes": d.Codes, "title": d.Class, "rules": d.Rules, "themes": d.Themes, "decorations": d.Decorations, "open": d.Open, "letters": d.Letters, "urls": o.urls, "token": o.session}
}
func student(d Data, id int) M {
	l := []Letter{}
	for _, v := range d.Letters {
		if v.From == id {
			v.Status = ""
			l = append(l, v)
		}
	}
	return M{"id": id, "names": d.Names, "title": d.Class, "rules": d.Rules, "theme": d.Themes[id], "decor": d.Decorations[id], "letters": l, "open": d.Open}
}
func (o *Office) rpc(q Request, local bool, host string) (M, error) {
	o.Lock()
	defer o.Unlock()
	err := func(m string) (M, error) { return nil, errors.New(m) }
	now := time.Now()
	d := o.data
	if q.Act == "info" {
		res := M{"ready": d.Hash != "", "local": local, "open": d.Open}
		if local && d.Hash == "" && len(o.initialNames) > 0 {
			res["initialNames"] = o.initialNames
		}
		return res, nil
	}
	pass := func() bool {
		return subtle.ConstantTimeCompare([]byte(digest(q.Password, d.Salt)), []byte(d.Hash)) == 1
	}
	bad := o.bad[host]
	retry := func() (M, error) {
		bad.count++
		bad.until = now.Add(45 * time.Second)
		o.bad[host] = bad
		return err("입장 정보가 맞지 않아요. 다시 확인해 주세요.")
	}
	if !now.Before(bad.until) {
		bad = fail{}
	}
	pup := q.Act == "student" || q.Act == "save" || q.Act == "theme"
	if pup {
		if !d.Open || d.Hash == "" {
			return err("지금은 편지를 받지 않아요. 선생님께 확인해 주세요.")
		}
		if bad.count >= 20 {
			return err("잠시 후 다시 시도해 주세요.")
		}
		id := slices.Index(d.Codes, q.Token)
		if id < 0 || clean(q.Name) != d.Names[id] {
			return retry()
		}
		delete(o.bad, host)
		if q.Act == "student" {
			return student(d, id), nil
		}
		d = clone(d)
		if q.Act == "theme" {
			if q.Id < 0 || q.Id >= 6 {
				return err("배경을 다시 골라 주세요.")
			}
			d.Themes[id] = q.Id
			if q.Decor != nil {
				if !q.Decor.valid() {
					return err("꾸미기 선택을 확인해 주세요.")
				}
				d.Decorations[id] = *q.Decor
			}
		} else {
			a := q.Item
			if utf8.RuneCountInString(a.Body) > d.Rules.Max || len(a.Stickers) > d.Rules.Limit {
				return err("우리 반 최대 글자 수와 스티커 개수를 확인해 주세요.")
			}
			a.Body = clean(strings.Map(func(r rune) rune {
				if unicode.Is(unicode.Cf, r) {
					return -1
				}
				return r
			}, a.Body))
			if utf8.RuneCountInString(strings.ReplaceAll(a.Body, " ", "")) < d.Rules.Min {
				return err(fmt.Sprintf("공백을 빼고 %d자 이상 써 주세요.", d.Rules.Min))
			}
			a.From = id
			a.Status = "pending"
			if a.To == id || a.To < 0 || a.To >= len(d.Names) || !valid(a.Body, 80) || a.Bg < 0 || a.Bg >= 24 || a.Font < 0 || a.Font > 2 || len(a.Stickers) > 2 {
				return err("내용과 받을 친구를 다시 확인해 주세요.")
			}
			for _, s := range a.Stickers {
				if s < 0 || s >= 60 {
					return err("스티커를 다시 골라 주세요.")
				}
			}
			if a.Stickers == nil {
				a.Stickers = []int{}
			}
			idx := slices.IndexFunc(d.Letters, func(l Letter) bool { return l.From == id && l.To == a.To })
			if (idx < 0 && a.Rev != 0) || (idx >= 0 && a.Rev != d.Letters[idx].Rev) {
				return err("다른 화면에서 수정했어요. 다시 입장해 확인해 주세요.")
			}
			a.Rev++
			if idx < 0 {
				d.Letters = append(d.Letters, a)
			} else {
				d.Letters[idx] = a
			}
		}
		if o.commit(d) != nil {
			return err("저장하지 못했어요. 선생님 컴퓨터의 저장 공간을 확인해 주세요.")
		}
		return student(d, id), nil
	}
	if !local {
		return err("선생님 컴퓨터에서만 사용할 수 있어요.")
	}
	if q.Act == "login" {
		if bad.count >= 10 {
			return err("45초 후 다시 시도해 주세요.")
		}
		if d.Hash == "" || !pass() {
			return retry()
		}
		delete(o.bad, host)
		o.session = key(32)
		o.last = now
		return o.state(), nil
	}
	setup := q.Act == "setup" && d.Hash == ""
	if !setup {
		if o.session == "" || o.session != q.Token || now.Sub(o.last) > 2*time.Hour {
			return err("선생님 로그인이 필요합니다. 새로고침 후 로그인해 주세요.")
		}
		o.last = now
	}
	if q.Act == "admin" {
		return o.state(), nil
	}
	if q.Act == "logout" {
		o.session = ""
		return M{}, nil
	}
	d = clone(d)
	switch q.Act {
	case "setup", "roster":
		if q.Act == "setup" && !setup {
			return err("이미 등록된 학급입니다.")
		}
		if q.Act == "roster" && d.Open {
			return err("마감한 뒤 수정해 주세요.")
		}
		if q.Rules != nil {
			if !q.Rules.valid() {
				return err("글자 수와 스티커 한도를 확인해 주세요.")
			}
			d.Rules = *q.Rules
		} else if setup {
			d.Rules = standardRules()
		}
		q.Title = clean(q.Title)
		if !valid(q.Title, 26) || len(q.Names) < 2 || len(q.Names) > 40 || len(q.Names) < len(d.Names) {
			return err("학급 이름과 명단을 확인해 주세요. 기존 번호는 유지합니다.")
		}
		seen := map[string]bool{}
		for i, v := range q.Names {
			name := clean(v)
			if !valid(name, 12) || seen[name] {
				return err("이름은 12자 이내로, 동명이인은 구분해서 입력해 주세요.")
			}
			seen[name] = true
			q.Names[i] = name
			if i >= len(d.Codes) {
				c := key(8)
				for slices.Contains(d.Codes, c) {
					c = key(8)
				}
				d.Codes = append(d.Codes, c)
				d.Themes = append(d.Themes, i%6)
				d.Decorations = append(d.Decorations, Decor{})
			}
		}
		d.Names = q.Names
		d.Class = q.Title
		if setup {
			if utf8.RuneCountInString(strings.TrimSpace(q.Password)) < 6 {
				return err("비밀번호를 6자 이상으로 정해 주세요.")
			}
			d.Letters = []Letter{}
			d.Salt = key(24)
			d.Hash = digest(q.Password, d.Salt)
		}
	case "toggle":
		d.Open = q.Open
	case "rotate":
		if q.Id < 0 || q.Id >= len(d.Codes) {
			return err("학생 번호가 잘못되었습니다.")
		}
		c := key(8)
		for slices.Contains(d.Codes, c) {
			c = key(8)
		}
		d.Codes[q.Id] = c
	case "review":
		for _, a := range q.Batch {
			if !slices.Contains([]string{"pending", "ok", "hide"}, a.Status) {
				return err("검토 상태를 확인해 주세요.")
			}
			idx := slices.IndexFunc(d.Letters, func(l Letter) bool { return l.To == a.To && l.From == a.From })
			if idx < 0 || d.Letters[idx].Rev != a.Rev {
				return err("학생이 편지를 수정했어요. 새로고침 후 다시 확인해 주세요.")
			}
			d.Letters[idx].Status = a.Status
		}
	case "erase":
		if bad.count >= 10 {
			return err("45초 후 다시 시도해 주세요.")
		}
		if !pass() || d.Open || q.Title != d.Class {
			return retry()
		}
		if o.commit(Data{}) != nil {
			return err("삭제에 실패했습니다.")
		}
		o.session = ""
		return M{}, nil
	default:
		return err("요청을 확인해 주세요.")
	}
	if o.commit(d) != nil {
		return err("저장할 수 없습니다. 저장 공간을 확인해 주세요.")
	}
	if setup {
		o.initialNames = nil
		o.session = key(32)
		o.last = now
	}
	return o.state(), nil
}
func (o *Office) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; img-src 'self' data: blob:; font-src data:; frame-ancestors 'none'; base-uri 'none'; object-src 'none'; form-action 'none'")
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	source, e := netip.ParseAddr(ip)
	dest, _ := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if e != nil || dest == nil || (!source.IsLoopback() && !source.IsPrivate()) || r.Host != dest.String() || (!dest.IP.IsLoopback() && !dest.IP.IsPrivate()) {
		http.Error(w, "교실 주소를 확인해 주세요.", 403)
		return
	}
	local := source.IsLoopback() && dest.IP.IsLoopback()
	if r.Method == "GET" && r.URL.Path == "/" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(app)
		return
	}
	if r.Method != "POST" || r.URL.Path != "/api" || r.Header.Get("Origin") != "http://"+r.Host || r.Header.Get("Content-Type") != "application/json" {
		http.NotFound(w, r)
		return
	}
	var q Request
	if json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&q) != nil {
		http.Error(w, "invalid", 400)
		return
	}
	v, err := o.rpc(q, local, ip)
	if err != nil {
		v = M{"error": err.Error()}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
func run() error {
	base, e := os.UserConfigDir()
	if e != nil {
		return e
	}
	root := filepath.Join(base, "ClassPostOffice")
	if e = os.MkdirAll(root, 0700); e != nil {
		return e
	}
	o := Office{file: filepath.Join(root, "class.json"), bad: make(map[string]fail), urls: []string{}}
	ln, e := net.Listen("tcp4", "0.0.0.0:8735")
	if e != nil {
		return fmt.Errorf("8735 포트가 사용 중입니다. 이미 실행했다면 http://127.0.0.1:8735 를 여세요. %v", e)
	}
	defer ln.Close()
	b, e := os.ReadFile(o.file)
	if e == nil {
		if json.Unmarshal(b, &o.data) != nil {
			return errors.New("학급 데이터를 확인해 주세요.")
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	// Older classes had only a background. Keep each student's saved theme.
	if !o.data.Rules.valid() {
		o.data.Rules = standardRules()
	}
	for len(o.data.Decorations) < len(o.data.Names) {
		o.data.Decorations = append(o.data.Decorations, Decor{})
	}
	if o.data.Hash == "" {
		o.initialNames = loadInitialNames()
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		ip, _, _ := net.ParseCIDR(a.String())
		if ip != nil && ip.To4() != nil && ip.IsPrivate() {
			o.urls = append(o.urls, "http://"+ip.String()+":8735/")
		}
	}
	url := "http://127.0.0.1:" + strconv.Itoa(8735) + "/"
	fmt.Println("마음우체국  |  학년말 롤링페이퍼")
	fmt.Println("Teacher / 교사용 주소  ", url)
	fmt.Println("Data / 저장 위치   ", o.file)
	fmt.Println("Keep this window open. 학생들이 작성하는 동안 이 창을 열어 주세요. 종료하려면 Ctrl+C")
	if os.Getenv("POSTOFFICE_NO_OPEN") == "" {
		switch runtime.GOOS {
		case "windows":
			exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
		case "darwin":
			exec.Command("open", url).Start()
		case "linux":
			exec.Command("xdg-open", url).Start()
		}
	}
	return (&http.Server{Handler: &o, ReadHeaderTimeout: 6 * time.Second, ReadTimeout: 12 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: 40 * time.Second}).Serve(ln)
}
func main() {
	if err := run(); err != nil {
		log.Println(err)
		fmt.Scanln()
	}
}
