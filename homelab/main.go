package main

import (
	"fmt"
	"time"
)

func main() {
	player := NewAudioPlayer("./ffplay.exe")

	// 注册状态回调
	player.OnLoaded = func(file string) {
		fmt.Printf("\n[开始播放] %s\n", file)
	}
	player.OnProgress = func(sec float64) {
		fmt.Printf("\r当前进度: %.2f 秒", sec)
	}
	player.OnError = func(file string) {
		fmt.Printf("\n[播放失败，已跳过] %s\n", file)
	}

	// 设置歌单并从第 0 首开始播放（播完第 1 首会自动无缝切到第 2 首）
	songs := []string{
		`D:\Music\晴天.flac`,
		`D:\Music\七里香.mp3`,
		`https://example.com`,
	}

	if err := player.SetPlaylist(songs, 0); err != nil {
		panic(err)
	}

	// 模拟业务操作
	time.Sleep(3 * time.Second)
	_ = player.SetVolume(60) // 调低音量，后续自动连播会继承 60% 音量

	time.Sleep(3 * time.Second)
	_ = player.Seek(30.5) // 快进到 30.5 秒

	time.Sleep(5 * time.Second)
	player.Next() // 手动切下一首

	// 阻塞演示
	select {}
}
