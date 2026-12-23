package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// FFplayEvent 对应 ffplay Stdout 输出的 JSON 行
type FFplayEvent struct {
	Time  *float64 `json:"time,omitempty"`
	Event string   `json:"event,omitempty"` // "loaded", "eof", "error"
	File  string   `json:"file,omitempty"`
}

// AudioPlayer 单进程常驻音频播放器
type AudioPlayer struct {
	binPath string

	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	isRunning   bool
	isClosed    bool // 主动调用 Close() 标记，防止触发保活重启
	volume      int  // 缓存当前音量(0-100)，进程崩溃重启后自动恢复
	currentFile string

	// 播放列表管理
	playlist []string
	curIndex int

	// 外部业务回调
	OnProgress func(sec float64)
	OnLoaded   func(file string)
	OnError    func(file string)
}

// NewAudioPlayer 初始化播放器（需传入一首初始音频或占位文件路径用于首次拉起进程）
func NewAudioPlayer(ffplayBinPath string) *AudioPlayer {
	return &AudioPlayer{
		binPath:  ffplayBinPath,
		volume:   100,
		curIndex: -1,
	}
}

// Start 启动常驻进程并开启保活守护
func (p *AudioPlayer) Start(initialFile string) error {
	p.mu.Lock()
	if p.isRunning {
		p.mu.Unlock()
		return nil
	}
	p.isClosed = false
	p.currentFile = filepath.ToSlash(initialFile)
	p.mu.Unlock()

	return p.spawnProcess(p.currentFile)
}

// spawnProcess 底层拉起 ffplay.exe（隐藏黑框 + 绑定管道 + 异常保活）
func (p *AudioPlayer) spawnProcess(bootFile string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.isClosed {
		return nil
	}

	// 注意：单进程模式下绝不加 -autoexit
	cmd := exec.Command(p.binPath, "-nodisp", "-loglevel", "quiet", bootFile)

	// Windows 核心设置：隐藏 CMD 控制台黑框
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("获取 Stdin 失败: %w", err)
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("获取 Stdout 失败: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动 ffplay 失败: %w", err)
	}

	p.cmd = cmd
	p.stdin = stdin
	p.isRunning = true

	// 如果之前调整过非 100% 音量，进程重启后自动同步音量
	if p.volume != 100 {
		_, _ = fmt.Fprintf(p.stdin, "vol %d\n", p.volume)
	}

	// 1. 异步读取 Stdout JSON 事件流
	go p.readEventsLoop(stdout)

	// 2. 进程保活守护协程
	go func() {
		_ = cmd.Wait()

		p.mu.Lock()
		p.isRunning = false
		shouldRestart := !p.isClosed
		resumeFile := p.currentFile
		p.mu.Unlock()

		// 非主动关闭导致的异常退出，延迟 500ms 自动拉起
		if shouldRestart {
			time.Sleep(500 * time.Millisecond)
			_ = p.spawnProcess(resumeFile)
		}
	}()

	return nil
}

// readEventsLoop 解析 C 端输出并驱动自动连播
func (p *AudioPlayer) readEventsLoop(stdout io.Reader) {
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "{") {
			continue
		}

		var ev FFplayEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}

		// 1. 进度更新
		if ev.Time != nil && p.OnProgress != nil {
			p.OnProgress(*ev.Time)
			continue
		}

		// 2. 生命周期事件
		switch ev.Event {
		case "loaded":
			if p.OnLoaded != nil {
				p.OnLoaded(ev.File)
			}
		case "error":
			if p.OnError != nil {
				p.OnError(ev.File)
			}
			// 遇到损坏文件自动跳过播放下一首
			p.Next()
		case "eof":
			// 自然播放结束，自动触发下一首
			p.Next()
		}
	}
}

// sendCmd 线程安全地向 Stdin 写入指令
func (p *AudioPlayer) sendCmd(format string, args ...any) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.isRunning || p.stdin == nil {
		return fmt.Errorf("播放器进程未运行")
	}
	_, err := fmt.Fprintf(p.stdin, format+"\n", args...)
	return err
}

// ================= 对外业务控制接口 =================

// SetPlaylist 设置播放列表并从指定索引开始播放
func (p *AudioPlayer) SetPlaylist(files []string, startIndex int) error {
	p.mu.Lock()
	p.playlist = make([]string, len(files))
	for i, f := range files {
		// 统一转为正斜杠，防止 Windows 反斜杠破坏 C 端输出的 JSON 格式
		p.playlist[i] = filepath.ToSlash(f)
	}
	p.curIndex = startIndex
	p.mu.Unlock()

	if startIndex >= 0 && startIndex < len(files) {
		return p.Load(files[startIndex])
	}
	return nil
}

// Load 立即切歌（发送 load 指令）
func (p *AudioPlayer) Load(filePath string) error {
	cleanPath := filepath.ToSlash(filePath)

	p.mu.Lock()
	p.currentFile = cleanPath
	running := p.isRunning
	p.mu.Unlock()

	if !running {
		return p.Start(cleanPath)
	}
	return p.sendCmd("load %s", cleanPath)
}

// Next 播放列表下一首（默认列表循环）
func (p *AudioPlayer) Next() {
	p.mu.Lock()
	if len(p.playlist) == 0 {
		p.mu.Unlock()
		return
	}
	p.curIndex = (p.curIndex + 1) % len(p.playlist)
	nextFile := p.playlist[p.curIndex]
	p.mu.Unlock()

	_ = p.Load(nextFile)
}

// Prev 播放列表上一首
func (p *AudioPlayer) Prev() {
	p.mu.Lock()
	if len(p.playlist) == 0 {
		p.mu.Unlock()
		return
	}
	p.curIndex = (p.curIndex - 1 + len(p.playlist)) % len(p.playlist)
	prevFile := p.playlist[p.curIndex]
	p.mu.Unlock()

	_ = p.Load(prevFile)
}

// TogglePause 暂停 / 恢复
func (p *AudioPlayer) TogglePause() error {
	return p.sendCmd("pause")
}

// Seek 跳转到指定秒数
func (p *AudioPlayer) Seek(seconds float64) error {
	return p.sendCmd("seek %.2f", seconds)
}

// SetVolume 设置音量 (0 ~ 100)
func (p *AudioPlayer) SetVolume(vol int) error {
	if vol < 0 {
		vol = 0
	} else if vol > 100 {
		vol = 100
	}
	p.mu.Lock()
	p.volume = vol
	p.mu.Unlock()

	return p.sendCmd("vol %d", vol)
}

// Close 彻底关闭播放器并销毁后台进程
func (p *AudioPlayer) Close() {
	p.mu.Lock()
	p.isClosed = true
	if p.stdin != nil {
		_, _ = fmt.Fprintln(p.stdin, "quit")
	}
	cmd := p.cmd
	p.mu.Unlock()

	// 兜底机制：如果 500ms 内未优雅退出则强制 Kill
	if cmd != nil && cmd.Process != nil {
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			_ = cmd.Process.Kill()
		}
	}
}

