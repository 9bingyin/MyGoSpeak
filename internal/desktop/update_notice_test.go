package desktop

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	ts "github.com/honeybbq/teamspeak-go"

	"mygospeak/internal/teamspeak"
)

func TestUpdateNotice(t *testing.T) {
	w, tester, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected}), nil)
	u := &w.updates
	u.enabled.Set(true)
	u.automaticChecks.Set(true)
	u.check = func(context.Context) (*mygo.Update, error) {
		return &mygo.Update{Version: "0.2.0", Notes: "Release notes"}, nil
	}
	steps := make(chan int, 4)
	u.install = func(_ *mygo.Update, ctx context.Context, progress func(int64, int64)) error {
		for {
			select {
			case n, ok := <-steps:
				if !ok {
					return nil
				}
				progress(int64(n), 100)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatal(err)
		}
		flush()
	}
	wait := func(label string) {
		t.Helper()
		waitForUI(t, flush, label, func() bool { return tester.HasExactText(label) })
	}
	w.checkUpdate(false)
	wait("发现新版本")
	notice, visible := tester.AccessByRole(ui.RoleStatus, "发现新版本")
	send, found := tester.AccessNamed("发送")
	if !visible || !found || notice.Bounds.Y+notice.Bounds.H > send.Bounds.Y {
		t.Fatal("update notice overlaps the chat composer")
	}
	click("下载")
	steps <- 36
	wait("36%")
	if !tester.HasExactText("正在下载") || tester.HasExactText("下载") {
		t.Fatal("expected a single download in progress")
	}
	if _, ok := tester.AccessByRole(ui.RoleProgress, "正在下载"); !ok {
		t.Fatal("missing accessible progress ring")
	}
	steps <- 100
	wait("正在安装")
	steps <- 12 // Delta failed, falling back to a full download.
	wait("12%")
	button, ok := tester.AccessNamed("关闭更新提示")
	if !ok {
		t.Fatal("missing dismiss button")
	}
	tester.ClickAt(button.Bounds.Center())
	flush()
	if tester.HasExactText("正在下载") {
		t.Fatal("dismissed notice still shown")
	}
	w.showSettings(settingsTabUpdates)
	flush()
	if !tester.HasExactText("12%") || !tester.HasText("Release notes") {
		t.Fatal("settings must retain progress and release notes")
	}
	w.settings.open.Set(false)
	flush()
	close(steps)
	wait("已就绪")
	click("重启")
	if !u.confirmRestart.Peek() {
		t.Fatal("restarting while connected must require confirmation")
	}
	click("取消")
}

func TestUpdateHistoryIsNotACheckResult(t *testing.T) {
	w, tester, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	u := &w.updates
	u.enabled.Set(true)
	u.lastCheck.Set(time.Now().Add(-time.Hour))
	w.showSettings(settingsTabUpdates)
	flush()
	if tester.HasExactText("当前已是最新版本") || !tester.HasText("上次成功检查") {
		t.Fatal("a saved check time does not mean the running version is current")
	}

	u.check = func(context.Context) (*mygo.Update, error) { return nil, nil }
	if err := tester.Click("检查更新"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "confirmed current version", func() bool { return tester.HasExactText("当前已是最新版本") })
	if _, ok := tester.AccessNamed("关闭更新提示"); ok {
		t.Fatal("unexpected notification when up to date")
	}

	cause := &url.Error{Op: "Get", URL: "https://example.org/?signature=private", Err: errors.New("offline")}
	u.check = func(context.Context) (*mygo.Update, error) { return nil, cause }
	if err := tester.Click("检查更新"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "failed check", func() bool { return tester.HasExactText("检查更新失败") })
	status, ok := tester.Find("检查更新失败")
	if !ok || u.checkErr != cause {
		t.Fatal("missing original check error")
	}
	tester.MoveTo(status.Center())
	tester.Advance(time.Second)
	if !tester.HasExactText("offline") || tester.HasText("signature=private") {
		t.Fatalf("unexpected error detail: %v", tester.Texts())
	}
	if tester.HasExactText("当前已是最新版本") {
		t.Fatal("the previous result is stale after a failed check")
	}
}

func TestManualUpdateStaysOnSettingsPage(t *testing.T) {
	defer mygo.Updater.SetPrereleases(mygo.Updater.Prereleases())
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), newTestStores(t.TempDir()))
	if _, err := w.stateStore.LoadUpdates(); err != nil {
		t.Fatal(err)
	}
	u := &w.updates
	u.enabled.Set(true)
	result := make(chan *mygo.Update, 1)
	u.check = func(ctx context.Context) (*mygo.Update, error) {
		select {
		case up := <-result:
			return up, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	w.showSettings(settingsTabUpdates)
	flush()
	if err := tester.Click("检查更新"); err != nil {
		t.Fatal(err)
	}
	flush()
	if !tester.HasExactText("正在检查") || tester.HasExactText("更新内容") {
		t.Fatal("expected inline checking status without an empty release card")
	}
	result <- &mygo.Update{Version: "0.2.0", Date: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), Notes: "- 改进语音连接稳定性\n- 修复 **频道列表** 的滚动问题"}
	waitForUI(t, flush, "inline release notes", func() bool { return tester.HasText("改进语音连接稳定性") })
	_, floating := tester.AccessNamed("关闭更新提示")
	if !tester.HasExactText("更新内容") || !tester.HasExactText("下载") || !tester.HasExactText("更新通道") || floating {
		t.Fatal("expected the release, download action and channel on the same page without a floating notice")
	}
	if err := tester.Click("预览版"); err != nil {
		t.Fatal(err)
	}
	flush()
	if tester.HasExactText("更新内容") || !tester.HasExactText("检查更新") {
		t.Fatal("switching channels should clear the old release")
	}
}

func TestDisableAutomaticChecks(t *testing.T) {
	stores := newTestStores(t.TempDir())
	if _, err := stores.State.LoadUpdates(); err != nil {
		t.Fatal(err)
	}
	w, tester, flush := newTestHarnessWithStores(t, newFakeSessionService(teamspeak.ServerSnapshot{}), stores)
	u := &w.updates
	u.enabled.Set(true)
	u.automaticChecks.Set(true)
	u.check = func(ctx context.Context) (*mygo.Update, error) {
		<-ctx.Done()
		return &mygo.Update{Version: "0.2.0"}, nil
	}
	w.showSettings(settingsTabUpdates)
	flush()
	w.saveUpdatePreferences()
	w.checkUpdate(false)
	flush()
	sw, ok := tester.AccessByRole(ui.RoleSwitch, "自动检查更新")
	if !ok {
		t.Fatal("missing automatic checks switch")
	}
	tester.ClickAt(sw.Bounds.Center())
	flush()
	if u.automaticChecks.Peek() || u.phase.Peek() != updateIdle {
		t.Fatal("disabling checks must cancel the pending check")
	}
	u.close()
	prefs, err := stores.State.LoadUpdates()
	if err != nil || prefs.AutomaticChecks || !prefs.LastCheck.IsZero() {
		t.Fatalf("unexpected saved preferences: %+v, %v", prefs, err)
	}
}

func TestAutomaticUpdateAndRetry(t *testing.T) {
	w, tester, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{}), nil)
	u := &w.updates
	u.enabled.Set(true)
	u.automaticChecks.Set(true)
	u.automaticDownloads.Set(true)
	u.check = func(context.Context) (*mygo.Update, error) { return &mygo.Update{Version: "0.2.0"}, nil }
	cause := errors.New("download failed")
	u.install = func(*mygo.Update, context.Context, func(int64, int64)) error { return cause }
	w.dispatch(func() { w.scheduleUpdateCheck(time.Second) })
	flush()
	tester.Advance(time.Second)
	waitForUI(t, flush, "automatic download", func() bool { return tester.HasExactText("更新失败") })
	if u.installErr != cause {
		t.Fatal("missing original installation error")
	}
	u.install = func(*mygo.Update, context.Context, func(int64, int64)) error { return nil }
	if err := tester.Click("重试"); err != nil {
		t.Fatal(err)
	}
	waitForUI(t, flush, "ready", func() bool { return tester.HasExactText("已就绪") })
	if u.installErr != nil {
		t.Fatal("successful retry retained the previous error")
	}
}

func TestUpdateRestartConfirmInlineInSettingsNoNestedModal(t *testing.T) {
	w, tt, flush := newTestHarness(t, newFakeSessionService(teamspeak.ServerSnapshot{Status: ts.StatusConnected}), nil)
	u := &w.updates
	u.enabled.Set(true)
	u.release.Set(&mygo.Update{Version: "0.2.0"})
	u.phase.Set(updateReady)
	w.showSettings(settingsTabUpdates)
	flush()

	if err := tt.Click("重启并更新"); err != nil {
		t.Fatal(err)
	}
	flush()
	if u.confirmRestart.Peek() {
		t.Fatal("inline confirmation in settings must not set global alert confirmRestart")
	}
	if !tt.HasExactText("重启将断开当前语音连接。") {
		t.Fatal("expected inline restart warning inside updates card")
	}
	noAlert := func(phase string) {
		t.Helper()
		for _, node := range tt.AccessAll() {
			if node.Role == ui.RoleAlertDialog {
				t.Fatalf("%s: must not mount alert dialog", phase)
			}
		}
	}
	noAlert("inline confirm open")

	// Dismissing Settings while inline confirmation is open must not flash an AlertDialog.
	tt.Key(0, ui.KeyEscape)
	flush()
	noAlert("immediately after Escape")
	tt.Advance(200 * time.Millisecond)
	noAlert("after settings exit animation")

	w.showSettings(settingsTabUpdates)
	flush()
	if tt.HasExactText("重启将断开当前语音连接。") {
		t.Fatal("reopening settings should reset inline confirmation")
	}
	if err := tt.Click("重启并更新"); err != nil {
		t.Fatal(err)
	}
	flush()
	if err := tt.Click("取消"); err != nil {
		t.Fatal(err)
	}
	flush()
	if tt.HasExactText("重启将断开当前语音连接。") {
		t.Fatal("cancel must dismiss inline restart confirmation")
	}
	if untracked := tt.Untracked(); len(untracked) > 0 {
		t.Fatalf("unexpected untracked signal reads: %v", untracked)
	}
}
