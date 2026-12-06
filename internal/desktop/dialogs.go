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

		ui.Column(c).Width(400).Padding(22).Gap(16).Children(func() {
			ui.Text(c, title).FontSize(17).Bold()

			ui.Form(c, func() {
				ui.Field(c, "服务器地址", func() {
					ui.TextInput(c.Key("connect-address"), &w.connectForm.address).
						Placeholder("例如 127.0.0.1 或 ts.example.com:9987").
						FillWidth()
				})

				ui.Field(c, "昵称", func() {
					ui.TextInput(c.Key("connect-nickname"), &w.connectForm.nickname).
						Placeholder("显示名称").
						FillWidth()
				})

				ui.Field(c, "书签名称（可选）", func() {
					ui.TextInput(c.Key("connect-name"), &w.connectForm.name).
						Placeholder("留空则使用服务器地址").
						FillWidth()
				})

				ui.Field(c, "服务器密码（可选）", func() {
					ui.TextInput(c.Key("connect-password"), &w.connectForm.serverPassword).
						Password().
						Placeholder("无密码可留空").
						FillWidth()
				})

				ui.Field(c, "默认频道（可选）", func() {
					ui.TextInput(c.Key("connect-channel"), &w.connectForm.defaultChannel).
						Placeholder("例如 Lobby").
						FillWidth()
				})
			})

			if w.connectForm.editingID == "" {
				ui.Checkbox(c, &w.connectForm.saveBookmark, "保存到左侧书签栏")
			}

			ui.Row(c).FillWidth().Gap(8).Children(func() {
				ui.Spacer(c)
				if ui.Button(c, "取消").Clicked() {
					w.connectForm.open = false
				}
				submit := ui.PrimaryButton(c, actionLabel).
					Disabled(strings.TrimSpace(w.connectForm.address) == "" || strings.TrimSpace(w.connectForm.nickname) == "")
				if submit.Clicked() {
					w.submitConnectForm()
				}
			})

			if w.snapshot.LastError != "" && w.connectForm.editingID == "" {
				ui.Text(c, "上次错误："+w.snapshot.LastError).FontSize(12).TextColor(t.Danger)
			}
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
		ui.Column(c).Width(340).Padding(22).Gap(14).Children(func() {
			ui.Text(c, "加入加密频道").FontSize(16).Bold()
			ui.Text(c, "频道："+w.passwordPrompt.channelName).FontSize(13).TextColor(c.Theme().TextMuted)

			input := ui.TextInput(c.Key("channel-password"), &w.passwordPrompt.password).
				Password().
				Placeholder("输入频道密码").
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

func (w *Window) renderDetailModal(c *ui.Context) {
	ui.Modal(c, &w.detailDialog.open, func() {
		t := c.Theme()

		ui.Column(c).Width(380).Padding(22).Gap(14).Children(func() {
			switch w.detailDialog.kind {
			case detailTargetChannel:
				w.renderChannelDetailContent(c, t)
			case detailTargetMember:
				w.renderMemberDetailContent(c, t)
			default:
				w.renderServerDetailContent(c, t)
			}

			ui.Row(c).FillWidth().Children(func() {
				ui.Spacer(c)
				if ui.Button(c, "关闭").Clicked() {
					w.detailDialog.open = false
				}
			})
		})
	})
}

func (w *Window) renderServerDetailContent(c *ui.Context, t *ui.Theme) {
	ui.Text(c, "服务器详情").FontSize(16).Bold()
	renderDetailField(c, t, "名称", w.snapshot.ServerTitle())
	addr := w.snapshot.Address
	if addr == "" {
		addr = "—"
	}
	renderDetailField(c, t, "地址", addr)
	renderDetailField(c, t, "状态", statusLabel(w.snapshot.Status, w.snapshot.Reconnecting))
	if w.snapshot.HasRoundTrip {
		renderDetailField(c, t, "延迟 (RTT)", fmt.Sprintf("%d ms", w.snapshot.RoundTrip.Milliseconds()))
	}
	renderDetailField(c, t, "频道数", fmt.Sprintf("%d", len(w.snapshot.View.Channels())))
	renderDetailField(c, t, "可见在线成员", fmt.Sprintf("%d", len(w.snapshot.View.Clients())))
}

func (w *Window) renderChannelDetailContent(c *ui.Context, t *ui.Theme) {
	ui.Text(c, "频道详情").FontSize(16).Bold()

	ch, ok := w.snapshot.View.Channel(w.detailDialog.channelID)
	if w.detailDialog.channelInfo != nil {
		ch = *w.detailDialog.channelInfo
		ok = true
	}
	if !ok {
		ui.Text(c, "频道信息不可用").FontSize(13).TextColor(t.TextMuted)
		return
	}

	renderDetailField(c, t, "名称", ch.Name)
	if ch.Topic != "" {
		renderDetailField(c, t, "主题", ch.Topic)
	}
	if ch.HasPassword {
		renderDetailField(c, t, "访问控制", "需要密码")
	}
	if ch.MaxClients >= 0 {
		renderDetailField(c, t, "人数上限", fmt.Sprintf("%d", ch.MaxClients))
	}
	if w.detailDialog.loading {
		ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Spinner(c)
			ui.Text(c, "正在加载频道描述…").FontSize(12).TextColor(t.TextMuted)
		})
	} else if w.detailDialog.loadError != "" {
		ui.Text(c, "加载描述失败："+w.detailDialog.loadError).FontSize(12).TextColor(t.Danger)
	} else if ch.Description != nil && *ch.Description != "" {
		renderDetailField(c, t, "描述", *ch.Description)
	}
}

func (w *Window) renderMemberDetailContent(c *ui.Context, t *ui.Theme) {
	ui.Text(c, "成员详情").FontSize(16).Bold()

	member, ok := w.snapshot.View.Client(w.detailDialog.clientID)
	if !ok {
		ui.Text(c, "成员信息不可用").FontSize(13).TextColor(t.TextMuted)
		return
	}

	renderDetailField(c, t, "昵称", member.Nickname)
	if member.UID != nil && *member.UID != "" {
		renderDetailField(c, t, "UID", string(*member.UID))
	}
	if ch, ok := w.snapshot.View.Channel(member.ChannelID); ok {
		renderDetailField(c, t, "所在频道", ch.Name)
	}
	if member.Version != nil && *member.Version != "" {
		renderDetailField(c, t, "客户端版本", *member.Version)
	}
	if member.Platform != nil && *member.Platform != "" {
		renderDetailField(c, t, "平台", *member.Platform)
	}

	var states []string
	if member.IsInputMuted != nil && *member.IsInputMuted {
		states = append(states, "已闭麦")
	}
	if member.IsOutputMuted != nil && *member.IsOutputMuted {
		states = append(states, "已静音")
	}
	if member.IsAway != nil && *member.IsAway {
		states = append(states, "离开")
	}
	if len(states) == 0 {
		states = append(states, "正常")
	}
	renderDetailField(c, t, "语音状态", strings.Join(states, " · "))
}

func renderDetailField(c *ui.Context, t *ui.Theme, label, value string) {
	ui.Column(c).FillWidth().Gap(3).Children(func() {
		ui.Text(c, label).FontSize(11).TextColor(t.TextMuted)
		ui.Text(c, value).FontSize(13).Selectable()
	})
}

func (w *Window) renderAudioSettingsModal(c *ui.Context) {
	ui.Modal(c, &w.audioModal.open, func() {
		t := c.Theme()

		ui.Column(c).Width(420).Padding(22).Gap(16).Children(func() {
			ui.Text(c, "音频设置").FontSize(17).Bold()

			changed := false

			ui.Form(c, func() {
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

			ui.Divider(c)

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "麦克风降噪").FontSize(13).Bold()
					ui.Text(c, "使用 RNNoise 实时抑制环境底噪与键盘声").FontSize(12).TextColor(t.TextMuted)
				})
				sw := ui.Switch(c.Key("audio-noise-suppression"), &w.audioModal.noiseSuppression).
					Label("启用麦克风降噪")
				if sw.Changed() {
					changed = true
				}
			})

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "自动平衡成员音量").FontSize(13).Bold()
					ui.Text(c, "按 EBU R128 自动平衡各发言人响度").FontSize(12).TextColor(t.TextMuted)
				})
				sw := ui.Switch(c.Key("audio-auto-leveling"), &w.audioModal.autoLeveling).
					Label("启用自动平衡成员音量")
				if sw.Changed() {
					changed = true
				}
			})

			if changed {
				w.applyAudioModalSettings()
			}

			if w.audioModal.hasStats {
				ui.Divider(c)
				s := w.audioModal.stats
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Children(func() {
						ui.Text(c, "语音引擎诊断").FontSize(12).Bold()
						ui.Spacer(c)
						if ui.Button(c, "刷新").FontSize(11).Padding(3, 8).Clicked() {
							w.refreshAudioStats()
						}
					})
					ui.Text(c, fmt.Sprintf(
						"抖动缓冲 %d ms · 收包 %d（乱序 %d / 迟到 %d / 重复 %d / 无效 %d）",
						s.JitterBufferMs, s.PacketsReceived, s.PacketsReordered, s.PacketsLate, s.PacketsDuplicate, s.PacketsInvalid,
					)).FontSize(11).TextColor(t.TextMuted)
					ui.Text(c, fmt.Sprintf(
						"丢包恢复 FEC %d / PLC %d · 欠载 %d / 采丢 %d · 流错误 播 %d / 采 %d",
						s.FramesFEC, s.FramesPLC, s.PlaybackUnderruns, s.CaptureDrops, s.PlaybackStreamErrors, s.CaptureStreamErrors,
					)).FontSize(11).TextColor(t.TextMuted)
				})
			}

			ui.Row(c).FillWidth().Children(func() {
				ui.Spacer(c)
				if ui.Button(c, "完成").Clicked() {
					w.audioModal.open = false
				}
			})
		})
	})
}
