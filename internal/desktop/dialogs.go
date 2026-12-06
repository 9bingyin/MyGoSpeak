package desktop

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"teamspeak-client/internal/storage"
	"teamspeak-client/internal/teamspeak"
)

func (w *Window) renderConnectModal(c *ui.Context) {
	ui.Modal(c, &w.connectForm.open, func() {
		t := c.Theme()
		title := "连接服务器"
		actionLabel := "连接"
		if w.connectForm.editingID != "" {
			title = "编辑书签"
			actionLabel = "保存"
		}

		canSubmit := strings.TrimSpace(w.connectForm.address) != "" && strings.TrimSpace(w.connectForm.nickname) != ""
		submitted := false

		ui.Column(c).Width(420).Padding(22).Gap(16).Children(func() {
			ui.Text(c, title).FontSize(17).Bold()

			ui.Form(c, func() {
				ui.Field(c, "服务器地址", func() {
					in := ui.TextInput(c.Key("connect-address"), &w.connectForm.address).
						AutoFocus().
						Placeholder("例如 127.0.0.1 或 ts.example.com:9987").
						FillWidth()
					if in.Submitted() {
						submitted = true
					}
				})

				ui.Field(c, "昵称", func() {
					in := ui.TextInput(c.Key("connect-nickname"), &w.connectForm.nickname).
						Placeholder("显示名称").
						FillWidth()
					if in.Submitted() {
						submitted = true
					}
				})

				ui.Field(c, "书签名称", func() {
					in := ui.TextInput(c.Key("connect-name"), &w.connectForm.name).
						Placeholder("可选，留空则使用服务器地址").
						FillWidth()
					if in.Submitted() {
						submitted = true
					}
				})

				ui.Field(c, "服务器密码", func() {
					in := ui.TextInput(c.Key("connect-password"), &w.connectForm.serverPassword).
						Password().
						Placeholder("可选，无密码可留空").
						FillWidth()
					if in.Submitted() {
						submitted = true
					}
				})

				ui.Field(c, "默认频道", func() {
					in := ui.TextInput(c.Key("connect-channel"), &w.connectForm.defaultChannel).
						Placeholder("可选，例如 Lobby").
						FillWidth()
					if in.Submitted() {
						submitted = true
					}
				})

				if w.connectForm.editingID == "" {
					ui.Field(c, "", func() {
						ui.Checkbox(c, &w.connectForm.saveBookmark, "保存为服务器书签")
					})
				}
			})

			if w.snapshot.LastError != "" && w.connectForm.editingID == "" {
				ui.Text(c, "上次错误："+w.snapshot.LastError).FontSize(12).TextColor(t.Danger)
			}

			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Spacer(c)
				if ui.Button(c, "取消").Clicked() {
					w.connectForm.open = false
				}
				submit := ui.PrimaryButton(c, actionLabel).Disabled(!canSubmit)
				if submit.Clicked() || (submitted && canSubmit) {
					w.submitConnectForm()
				}
			})
		})
	})
}

func (w *Window) submitConnectForm() {
	address := strings.TrimSpace(w.connectForm.address)
	nickname := strings.TrimSpace(w.connectForm.nickname)
	if address == "" || nickname == "" {
		return
	}

	name := strings.TrimSpace(w.connectForm.name)
	if name == "" {
		name = address
	}

	bookmarkID := w.connectForm.editingID
	if w.connectForm.saveBookmark || bookmarkID != "" {
		next := slices.Clone(w.savedBookmarks)
		if bookmarkID == "" {
			bookmarkID = fmt.Sprintf("srv-%d", time.Now().UnixNano())
			next = append(next, storage.Bookmark{
				ID:             bookmarkID,
				Name:           name,
				Address:        address,
				Nickname:       nickname,
				ServerPassword: w.connectForm.serverPassword,
				DefaultChannel: strings.TrimSpace(w.connectForm.defaultChannel),
			})
		} else {
			for i := range next {
				if next[i].ID == bookmarkID {
					next[i].Name = name
					next[i].Address = address
					next[i].Nickname = nickname
					next[i].ServerPassword = w.connectForm.serverPassword
					next[i].DefaultChannel = strings.TrimSpace(w.connectForm.defaultChannel)
					break
				}
			}
		}
		w.saveBookmarks(next)
	}

	shouldConnect := w.connectForm.connectNow
	params := teamspeak.ConnectParams{
		BookmarkID:     bookmarkID,
		Address:        address,
		Nickname:       nickname,
		ServerPassword: w.connectForm.serverPassword,
		DefaultChannel: strings.TrimSpace(w.connectForm.defaultChannel),
	}
	w.connectForm.open = false

	if shouldConnect {
		w.connectWithParams(params)
	}
}

func (w *Window) renderChannelPasswordModal(c *ui.Context) {
	ui.Modal(c, &w.passwordPrompt.open, func() {
		ui.Column(c).Width(360).Padding(22).Gap(14).Children(func() {
			ui.Column(c).Gap(4).Children(func() {
				ui.Text(c, "加入加密频道").FontSize(17).Bold()
				ui.Text(c, "请输入“"+w.passwordPrompt.channelName+"”的频道密码。").
					FontSize(13).
					TextColor(c.Theme().TextMuted)
			})

			input := ui.TextInput(c.Key("channel-password"), &w.passwordPrompt.password).
				AutoFocus().
				Password().
				Placeholder("频道密码").
				FillWidth()
			if input.Submitted() {
				w.confirmChannelPassword()
			}

			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Spacer(c)
				if ui.Button(c, "取消").Clicked() {
					w.passwordPrompt.open = false
				}
				if ui.PrimaryButton(c, "加入").Clicked() {
					w.confirmChannelPassword()
				}
			})
		})
	})
}

func (w *Window) confirmChannelPassword() {
	gen := w.passwordPrompt.sessionGen
	cid := w.passwordPrompt.channelID
	pwd := w.passwordPrompt.password
	w.passwordPrompt.open = false
	w.passwordPrompt.password = ""
	w.joinChannel(gen, cid, pwd)
}

func (w *Window) renderDeleteBookmarkAlert(c *ui.Context) {
	choice := ui.AlertDialogWith(
		c,
		&w.deleteConfirm.open,
		"删除书签“"+w.deleteConfirm.bookmarkName+"”？",
		"此操作无法撤销，但不会影响当前已建立的连接。",
		ui.AlertButton{Label: "取消"},
		ui.AlertButton{Label: "删除", Destructive: true},
	)
	if choice == 1 {
		w.deleteBookmark(w.deleteConfirm.bookmarkID)
		w.deleteConfirm.bookmarkID = ""
		w.deleteConfirm.bookmarkName = ""
	}
}

func (w *Window) renderAudioSettingsModal(c *ui.Context) {
	ui.Modal(c, &w.audioModal.open, func() {
		t := c.Theme()

		ui.Column(c).Width(440).Padding(22).Gap(16).Children(func() {
			ui.Text(c, "音频设置").FontSize(17).Bold()

			changed := false

			ui.Form(c, func() {
				ui.Fieldset(c, "音频设备", func() {
					ui.Field(c, "麦克风输入", func() {
						sel := ui.Select(c.Key("audio-input-device"), &w.audioModal.selectedInputLabel, w.audioModal.inputLabels).
							FillWidth()
						if sel.Changed() {
							changed = true
						}
					})

					ui.Field(c, "扬声器输出", func() {
						sel := ui.Select(c.Key("audio-output-device"), &w.audioModal.selectedOutputLabel, w.audioModal.outputLabels).
							FillWidth()
						if sel.Changed() {
							changed = true
						}
					})
				})

				ui.Fieldset(c, "语音处理", func() {
					ui.Field(c, "麦克风降噪", func() {
						sw := ui.Switch(c.Key("audio-noise-suppression"), &w.audioModal.noiseSuppression).
							Label("启用麦克风降噪")
						if sw.Changed() {
							changed = true
						}
					}).Description("使用 RNNoise 实时抑制环境底噪与键盘声")

					ui.Field(c, "回声消除", func() {
						sw := ui.Switch(c.Key("audio-echo-cancellation"), &w.audioModal.echoCancellation).
							Label("启用回声消除")
						if sw.Changed() {
							changed = true
						}
					}).Description("使用 WebRTC AEC3 消除扬声器外放回声")

					ui.Field(c, "自动平衡成员音量", func() {
						sw := ui.Switch(c.Key("audio-auto-leveling"), &w.audioModal.autoLeveling).
							Label("启用自动平衡成员音量")
						if sw.Changed() {
							changed = true
						}
					}).Description("基于 BS.1770 K 加权与语音/噪声估计自适应平衡各发言人响度")
				})
			})

			if changed {
				w.applyAudioModalSettings()
			}

			if w.audioModal.hasStats {
				ui.Divider(c)
				s := w.audioModal.stats
				ui.Column(c).FillWidth().Gap(5).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
						ui.Text(c, "语音引擎诊断").FontSize(12).FontWeight(600)
						ui.Spacer(c)
						if ui.Button(c, "刷新").FontSize(11).Padding(3, 8).Clicked() {
							w.refreshAudioStats()
						}
					})
					ui.Text(c, fmt.Sprintf(
						"抖动缓冲 %d ms · 收包 %d（乱序 %d / 迟到 %d / 重复 %d / 无效 %d）",
						s.JitterBufferMs, s.PacketsReceived, s.PacketsReordered, s.PacketsLate, s.PacketsDuplicate, s.PacketsInvalid,
					)).FontSize(11).FontFeatures("tnum").TextColor(t.TextMuted)
					ui.Text(c, fmt.Sprintf(
						"丢包恢复 FEC %d / PLC %d · 欠载 %d / 采丢 %d · 流错误 播 %d / 采 %d",
						s.FramesFEC, s.FramesPLC, s.PlaybackUnderruns, s.CaptureDrops, s.PlaybackStreamErrors, s.CaptureStreamErrors,
					)).FontSize(11).FontFeatures("tnum").TextColor(t.TextMuted)
				})
			}

			ui.Row(c).FillWidth().Children(func() {
				ui.Spacer(c)
				if ui.PrimaryButton(c, "完成").Clicked() {
					w.audioModal.open = false
				}
			})
		})
	})
}
