# TeamSpeak 客户端功能清单（基于 `teamspeak-go v1.0.0-beta.27` 全量能力）

本文档按功能层级完整梳理 `github.com/honeybbq/teamspeak-go@v1.0.0-beta.27` 提供的全部能力，并对照当前桌面客户端状态标注进度：

- `[x]` 已在当前客户端接入并可用
- `[ ]` 尚未接入或仅部分接入（括注说明）

---

## L1. 身份、连接与传输基础层

### 1.1 身份管理（`identity`）

- [x] 自动生成、持久化与解析本地身份（`identity.Generate`、`identity.Parse`、`Identity.Export`）
- [ ] 查看身份详情：公钥、安全等级、TS3(SHA-1) / TS6(SHA-256) UID（`PublicKey`、`SecurityLevel`、`Offset`、`UID`、`UIDAlgorithmForVersion`）
- [ ] 身份安全等级离线提升（PoW 挖矿进度与取消：`UpgradeToLevel`）
- [ ] 多身份切换、导入与导出（TS3 `.ini` / 导出串格式）

### 1.2 地址解析与连接配置（`client` / `versions`）

- [x] 基础连接与断开（`client.New`、`Connect`、`Disconnect`、`WithServerPassword`、`WithDefaultChannel`）
- [x] 断线自动重连（`WithReconnect`、`DefaultBackoffPolicy`、`DefaultShouldRetry`）
- [x] 连接日志接入（`WithLogger`）
- [ ] 自定义断开附言（`DisconnectWithMessage`）
- [ ] 默认频道密码、权限密钥、初始元数据配置（`WithDefaultChannelPassword`、`WithPrivilegeKey`、`WithMetaData`）
- [ ] 昵称服务器查询与自定义解析器 / TSDNS 查询（`WithNicknameLookup`、`WithResolver`、`NewResolver`、`LookupTSDNS`）
- [ ] 客户端版本标识选择（`WithVersion`、`versions`）
- [ ] 自定义底层 UDP 传输代理（`WithPacketConn`，用于代理/隧道）
- [ ] 结构化连接与握手生命周期追踪（`WithTrace`、`Trace`、`ConnectPhase`）
- [ ] 实时网络延迟与服务器能力展示（`RoundTrip`、`ServerCapabilities`、`HasExtension`、欢迎消息 `WelcomeMessage`、主机消息 `HostMessage` / `HostMessageMode`）
- [ ] 协议级中间件扩展：命令/命令行/事件中间件与反洪泛限流重试（`WithCommandMiddleware`、`WithLineMiddleware`、`WithEventMiddleware`、`FloodWait`）

---

## L2. 实时语音与服务器状态视图层

### 2.1 语音收发与密语（`client`）

- [x] 上行/下行 Opus 语音收发（`SendVoice`、`NewVoiceReceiver`、`VoiceReceiver.Read`）
- [ ] 语音接收器非阻塞读取与丢包统计展示（`VoiceReceiver.TryRead`、`VoiceReceiver.Dropped`）
- [ ] 定向密语（Whisper）给指定客户端或频道（`SendWhisper`、`WhisperTargets`）
- [ ] 按分组密语：服务器组、频道组、频道指挥官、全部客户端（`SendGroupWhisper`、`WhisperToServerGroup`、`WhisperToChannelGroup`、`WhisperToChannelCommanders`、`WhisperToAllClients`）
- [ ] 服务端侧屏蔽/取消屏蔽指定客户端声音（`MuteClients`、`UnmuteClients`）

### 2.2 实时视图与频道订阅（`client`）

- [x] 订阅全部频道与实时服务器状态快照（`SubscribeAllChannels`、`View`、`OnViewReady`、`OnViewChanged`、`Channels`、`Clients`、`ClientsIn`）
- [ ] 按需订阅/取消订阅单个频道或全部取消订阅（`SubscribeChannel`、`UnsubscribeChannel`、`UnsubscribeAllChannels`）
- [ ] 等待视图就绪与按 ID 查询组/路径（`WaitView`、`ChannelTree`、`Path`、`ServerGroup`、`ChannelGroup`、`ServerName`、`ServerIconID`、`ServerBannerImageURL`）
- [ ] 完整连接事件订阅与 UI 提示（已接入 `OnConnected`、`OnDisconnected`、`OnKicked`、`OnTextMessage`、`OnViewReady`、`OnViewChanged`；待接入进出/移动/更新/频道变更/组变更/服务器编辑/订阅变更等细粒度事件通知：`OnClientEnter`、`OnClientLeave`、`OnClientMoved`、`OnClientUpdated`、`OnClientServerGroupAdded`、`OnClientServerGroupRemoved`、`OnClientChannelGroupChanged`、`OnChannelCreated`、`OnChannelEdited`、`OnChannelMoved`、`OnChannelDeleted`、`OnChannelDescriptionChanged`、`OnChannelPasswordChanged`、`OnChannelSubscribed`、`OnChannelUnsubscribed`、`OnServerEdited`、`OnNotification`）

---

## L3. 文字聊天与即时互动层

- [x] 频道聊天、服务器聊天、私聊消息收发（`SendChannelMessage`、`SendServerMessage`、`SendPrivateMessage`、`OnTextMessage`）
- [ ] 私聊正在输入状态（发送与展示：`SendChatComposing`、`OnClientChatComposing`）
- [ ] 通知对方已关闭私聊窗口（`ClosePrivateChat`、`OnClientChatClosed`）
- [ ] 戳一戳（Poke）发送与弹窗接收（`PokeClient`、`OnPoked`）
- [ ] 离线消息箱：发送、列表、读取、标记已读、删除（`SendOfflineMessage`、`ListMessages`、`GetMessage`、`UpdateMessageFlag`、`DeleteMessage`）
- [ ] 插件自定义消息收发（`SendPluginCommand`、`PluginToChannel`、`PluginToServer`、`PluginToClient`、`OnPluginCommand`）

---

## L4. 频道管理层

- [x] 浏览频道树、加入频道（含密码输入）与查看频道详情（`MoveClient`、`GetChannelInfo`）
- [ ] 单独拉取频道描述（`GetChannelDescription`）与校验频道密码（`VerifyChannelPassword`）
- [ ] 创建频道：名称、父频道、排序、临时/半永久/永久、默认频道、密码、编码与质量、延迟因子、未加密标志、人数/家族人数上限、主题、描述、语音播报名、频道 Banner（`CreateChannel`、`ChannelCreateOptions`）
- [ ] 编辑频道属性（`EditChannel`、`ChannelEditOptions`）
- [ ] 删除频道（含强制删除选项：`DeleteChannel`、`ChannelDeleteOptions`）
- [ ] 移动/重排频道层级与顺序（`MoveChannel`、`ChannelMoveOptions`）
- [ ] 服务端频道列表与名称搜索（`ListChannels`、`FindChannels`）
- [ ] 频道图标设置（`SetChannelIcon`）
- [ ] 频道权限管理：查询、单条与批量增删（`ListChannelPermissions`、`AddChannelPermission`、`DeleteChannelPermission`、`AddChannelPermissions`、`DeleteChannelPermissions`）
- [ ] 频道-客户端覆盖权限管理：查询、单条与批量增删（`ListChannelClientPermissions`、`AddChannelClientPermission`、`DeleteChannelClientPermission`、`AddChannelClientPermissions`、`DeleteChannelClientPermissions`）

---

## L5. 用户、资料与个人状态层

### 5.1 自身状态（`UpdateClient` / `ClientUpdateOptions`）

- [x] 同步本地闭麦与静音状态到服务器（`IsInputMuted`、`IsOutputMuted`）
- [ ] 在线修改昵称与语音播报昵称（`Nickname`、`NicknamePhonetic`）
- [ ] 离开状态（AFK）及自定义离开消息（`IsAway`、`AwayMessage`）
- [ ] 申请发言权（Talk Power）与附言（`IsRequestingTalk`、`TalkRequestMessage`）
- [ ] 频道指挥官（Channel Commander）开关（`IsChannelCommander`）
- [ ] 录音状态标识（`IsRecording`）
- [ ] 硬件可用状态上报（`HasInputHardware`、`HasOutputHardware`）
- [ ] 徽章（Badges）与客户端元数据设置（`Badges`、`MetaData`）

### 5.2 在线成员与客户端数据库（`api_clients.go`）

- [x] 查看在线成员列表与基础检查器信息（基于 `ServerView`）
- [ ] 拉取在线客户端完整属性与实时连接质量统计（丢包、延迟、带宽、流量：`GetClientProperties`、`GetClientConnectionInfo`、`ListClients`）
- [ ] 在线成员搜索与 ID/UID/DBID 互查（`FindClients`、`FindClientsWith`、`GetClientIDs`、`GetClientUIDByID`、`GetClientUIDInfoByID`、`GetClientDBIDByUID`、`GetClientNameByUID`、`GetClientNameByDBID`）
- [ ] 编辑他人描述与授予/撤销发言权（`EditClient`、`ClientEditOptions`：`Description`、`IsTalker`）
- [ ] 移动他人或批量移动成员至指定频道（`MoveClient`、`MoveClients`）
- [ ] 客户端图标设置（`SetClientIcon`）
- [ ] 自定义属性（Custom Properties）读写与搜索（`SetCustomProperty`、`DeleteCustomProperty`、`ListCustomProperties`、`FindCustomProperty`）
- [ ] 客户端个人权限管理：查询、单条与批量增删（`ListClientPermissions`、`AddClientPermission`、`DeleteClientPermission`、`AddClientPermissions`、`DeleteClientPermissions`）
- [ ] 历史客户端数据库管理：分页列表、迭代、搜索、详情、编辑描述、删除记录（`ListClientDatabase`、`IterateClientDatabase`、`FindClientDatabase`、`FindClientDatabaseByUID`、`GetClientDatabaseInfo`、`EditClientDatabase`、`DeleteClientDatabase`）

---

## L6. 文件传输、头像与图标层

### 6.1 传统文件浏览器与传输（TS3 / TS6 `api_files.go` / `transfer.go`）

- [ ] 频道文件浏览器：列目录、递归列目录、查看文件信息（`ListFiles`、`ListFilesRecursive`、`GetFileInfo`）
- [ ] 文件目录操作：新建目录、重命名、删除文件（`CreateDirectory`、`RenameFile`、`DeleteFile`）
- [ ] 文件上传与下载（含断点续传、进度回调、底层传输控制：`UploadFile`、`DownloadFile`、`InitFileUpload`、`InitFileDownload`、`UploadFileData`、`DownloadFileData`、`DialFileTransfer`）
- [ ] 传输任务管理：查看进行中的传输与中止传输（`ListActiveTransfers`、`StopFileTransfer`）

### 6.2 TeamSpeak 6 S3 对象存储文件传输（`client/s3.go`）

- [ ] TS6 S3 文件列表、批量重命名、批量删除（`ListS3Files`、`RenameS3File`、`RenameS3Files`、`DeleteS3File`、`DeleteS3Files`）
- [ ] TS6 S3 文件上传与下载（预签名流式传输与完成确认：`UploadS3File`、`DownloadS3File`、`InitS3FileUpload`、`CompleteS3FileUpload`、`InitS3FileDownload`、`UploadS3FileData`、`DownloadS3FileData`）

### 6.3 头像与图标（`api_avatars.go` / `client/avatars.go` / `client/s3_avatars.go`）

- [ ] 用户头像下载展示、上传与移除（传统与 S3 自动适配：`DownloadAvatar`、`UploadAvatar`、`RemoveAvatar`、`DownloadS3Avatar`、`UploadS3Avatar`、`RemoveS3Avatar`、`AvatarFileName`、`ClientUpdateOptions.Avatar`）
- [ ] 服务器/频道/服务器组/频道组/客户端图标下载缓存、上传与删除（`DownloadIcon`、`UploadIcon`、`RemoveIcon`、`DownloadS3Icon`、`UploadS3Icon`、`RemoveS3Icon`、`IconIDOf`、`IconFileName`）

---

## L7. 权限、用户组与访问控制层

### 7.1 服务器组管理（`api_server.go` / `api_permission_batches.go`）

- [ ] 服务器组 CRUD：列表、创建、复制、重命名、删除、设置图标（`ListServerGroups`、`CreateServerGroup`、`CopyServerGroup`、`RenameServerGroup`、`DeleteServerGroup`、`SetServerGroupIcon`）
- [ ] 服务器组成员管理：查看成员、查询某人所属组、单个与批量添加/移出（`ListServerGroupClients`、`GetServerGroupsByClient`、`AddClientToServerGroup`、`RemoveClientFromServerGroup`、`AddClientsToServerGroup`、`RemoveClientsFromServerGroup`）
- [ ] 服务器组权限管理：查询、单条与批量增删（含按组类型批量：`ListServerGroupPermissions`、`AddServerGroupPermission`、`DeleteServerGroupPermission`、`AddServerGroupPermissions`、`DeleteServerGroupPermissions`、`AddServerGroupPermissionByType`、`DeleteServerGroupPermissionByType`、`AddServerGroupPermissionsByType`、`DeleteServerGroupPermissionsByType`）

### 7.2 频道组管理（`api_groups.go` / `api_permission_batches.go`）

- [ ] 频道组 CRUD：列表、创建、复制、重命名、删除、设置图标（`ListChannelGroups`、`CreateChannelGroup`、`CopyChannelGroup`、`RenameChannelGroup`、`DeleteChannelGroup`、`SetChannelGroupIcon`）
- [ ] 频道组成员分配与查询（`SetClientChannelGroup`、`ListChannelGroupClients`）
- [ ] 频道组权限管理：查询、单条与批量增删（`ListChannelGroupPermissions`、`AddChannelGroupPermission`、`DeleteChannelGroupPermission`、`AddChannelGroupPermissions`、`DeleteChannelGroupPermissions`）

### 7.3 权限诊断与访问凭证（`api_groups.go` / `api_server.go`）

- [ ] 权限全表与自身权限查询（可用于前端按权限显隐菜单：`ListPermissions`、`GetPermissionIDByName`、`GetOwnPermission`、`GetOwnPermissions`、`FindPermission`、`GetPermissionOverview`、`ResetPermissions`）
- [ ] 权限密钥（Privilege Keys / Token）：列表、生成、删除、使用（`ListPrivilegeKeys`、`AddPrivilegeKey`、`DeletePrivilegeKey`、`UsePrivilegeKey`）
- [ ] 临时服务器密码管理：列表、添加、删除（`ListTempPasswords`、`AddTempPassword`、`DeleteTempPassword`）
- [ ] 服务器密码校验（`VerifyServerPassword`）

---

## L8. 社区治理与审计层

- [ ] 踢出频道 / 踢出服务器（单个与批量：`KickClient`、`KickClients`、`ClientKickOptions`）
- [ ] 封禁管理：按规则添加封禁、封禁在线成员（单个/批量）、列表、搜索、单条删除、清空封禁（`AddBan`、`BanClient`、`BanClients`、`ListBans`、`FindBans`、`DeleteBan`、`DeleteAllBans`）
- [ ] 投诉管理：提交投诉、列表、删除单条/清空某人投诉（`AddComplaint`、`ListComplaints`、`DeleteComplaint`、`DeleteAllComplaints`）
- [ ] 服务器审计日志：分页查看日志与写入自定义日志条目（`ViewLog`、`AddLog`）

---

## L9. 虚拟服务器与实例管理层

### 9.1 当前虚拟服务器管理（`api_server.go` / `api_instance.go`）

- [ ] 虚拟服务器详细信息与实时变量/连接统计（`GetServerInfo`、`GetServerVariables`、`GetConnectionInfo`、`GetVersion`、`WhoAmI`）
- [ ] 编辑虚拟服务器配置：名称、欢迎语、密码、最大人数、Banner、主机消息、安全等级要求、反洪泛参数等（`EditServer`、`SetServerIcon`）
- [ ] 虚拟服务器快照备份与恢复（`CreateServerSnapshot`、`DeployServerSnapshot`）

### 9.2 服务器实例与多虚拟服务器管理（`api_instance.go` / `api_access.go`）

- [ ] 宿主机信息、实例信息、实例编辑与监听绑定列表（`GetHostInfo`、`GetInstanceInfo`、`EditInstance`、`ListBindings`、`GetServerIDByPort`）
- [ ] 多虚拟服务器生命周期管理与全局广播（`ListServers`、`CreateServer`、`StartServer`、`StopServer`、`DeleteServer`、`StopInstance`、`SendGlobalMessage`）
- [ ] WebQuery API Key 管理：列表、创建（含作用域与有效期）、删除（`ListAPIKeys`、`AddAPIKey`、`DeleteAPIKey`）
- [ ] ServerQuery 登录凭据管理：列表、创建、修改密码、删除（`ListQueryLogins`、`AddQueryLogin`、`SetQueryLogin`、`DeleteQueryLogin`）

---

## L10. TeamSpeak 6 屏幕共享层（`stream`，实验性）

> 说明：`teamspeak-go/stream` 负责完整的 TS6 屏幕共享发现、权限审批与 WebRTC 信令（SDP / ICE），音视频编解码与 WebRTC 传输需在客户端结合 Pion WebRTC 及桌面采集/渲染实现。

- [ ] 服务端能力检测与频道流发现（`stream.New`、`Supported`、`List`、`Get`、`OnStarted`、`OnUpdated`、`OnStopped`、`OnError`、`OnWarning`、`Close`）
- [ ] 观看他人屏幕共享：发起观看请求、WebRTC Answer/ICE 交换、重协商、退出观看与事件回调（`Watch`、`View.Offer`、`View.Answer`、`View.SendCandidate`、`View.OnOffer`、`View.OnCandidate`、`View.OnClosed`、`View.Leave`）
- [ ] 发布本机屏幕共享：创建流、接收/审批观众加入请求（同意携带 Offer / 拒绝附言）、观众列表与进出通知、踢出/关闭观众连接、停止共享（`Publish`、`Published.OnRequest`、`JoinRequest.Accept`、`JoinRequest.Deny`、`Published.Viewers`、`OnViewerJoined`、`OnViewerLeft`、`ViewerPeer`、`Published.Stop`、`Published.OnEnded`）
- [ ] 底层自定义信令消息透传（`SendSignal`、`OnSignal`、`RawSignal`）

---

## L11. ServerQuery 管理终端与协议扩展层（`serverquery` / 底层命令）

- [ ] ServerQuery 客户端管理模式接入（支持 Raw TCP、SSH + 主机指纹校验 `KnownHosts`、WebQuery HTTP API、自定义传输：`serverquery.New`、`TCP`/`TCPLogin`、`SSH`/`SSHGuest`、`Web`/`WebGuest`、`Custom`）
- [ ] ServerQuery 会话控制：选服、登录/登出、事件分类注册与注销、传输统计（`Use`、`Login`、`Logout`、`RegisterNotifications`、`UnregisterNotifications`、`Stats`、`ServerVersion`、`ServerFamily`）
- [ ] 原始命令执行终端（调试/高级运维：`Exec`、`ExecNoWait`、`Send`）
