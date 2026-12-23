(function () {
  var STORAGE_KEY = 'gm_lang';

  function detectBrowserLang() {
    try {
      var list = (navigator.languages && navigator.languages.length) ? navigator.languages : [navigator.language || 'en'];
      for (var i = 0; i < list.length; i++) {
        var tag = String(list[i] || '').toLowerCase();
        if (tag.indexOf('zh') === 0) return 'zh';
        if (tag) return 'en';
      }
    } catch (_) {}
    return 'zh';
  }

  function getLang() {
    try {
      var saved = localStorage.getItem(STORAGE_KEY);
      if (saved === 'zh' || saved === 'en') return saved;
    } catch (_) {}
    return detectBrowserLang();
  }

  var LANG = getLang();

  var EXACT = {
    // Navigation & shell
    '概览': 'Overview',
    '上传': 'Upload',
    '云端下载': 'Download',
    '设置': 'Settings',
    '主导航': 'Main navigation',
    '页面内容': 'Page content',
    '语言': 'Language',
    '界面语言': 'Interface Language',
    '中 / EN': '中文 / EN',
    '中文': '中文',
    'English': 'English',
    '未登录 Google': 'Google Not Signed In',
    '下载': 'Download',
    '空闲': 'Idle',
    '上传中': 'Uploading',
    '下载中': 'Downloading',
    '已暂停': 'Paused',
    '空闲（等待下一批）': 'Idle (waiting for next batch)',
    '正在中止': 'Stopping',
    '已中止': 'Stopped',
    '上次因容器重启中止': 'Stopped by container restart',
    '容器正在关闭': 'Stopped by container restart',
    '已完成': 'Completed',
    '完成，有失败项': 'Completed with errors',
    '已中断': 'Interrupted',
    '空文件（0 B），已自动跳过': 'Empty file (0 B), auto-skipped',
    '疑似文件损坏（Google 拒收），已自动跳过': 'Likely corrupted (rejected by Google), auto-skipped',
    'Google 拒收（文件可能已损坏或格式不支持），已自动跳过': 'Rejected by Google (file may be corrupted or unsupported), auto-skipped',

    // Auth modal
    '第一次使用，先设置一个访问密码': 'First-time setup: create an access password',
    '输入访问密码继续': 'Enter access password to continue',
    '访问密码': 'Access password',
    '设置访问密码（至少 6 位）': 'Set access password (min 6 chars)',
    '再输入一次': 'Confirm password',
    '继续': 'Continue',
    '密码至少 6 位': 'Password must be at least 6 characters',
    '两次输入不一致': 'Passwords do not match',
    '需要登录': 'Authentication required',
    '当前密码不对': 'Incorrect current password',
    '无法连接后端，请确认服务已经启动': 'Cannot reach backend; verify the service is running',
    '退出当前页面登录？': 'Sign out of the web console?',
    '已保存': 'Saved',
    '处理中…': 'Working…',
    '加载中…': 'Loading…',
    '确定': 'Confirm',
    '取消': 'Cancel',
    '关闭': 'Close',
    '保存': 'Save',
    '清除': 'Clear',
    '退出': 'Sign Out',
    '显示': 'Show',
    '隐藏': 'Hide',
    '全部': 'All',

    // Overview & pipeline
    '刷新索引': 'Refresh Index',
    '正在刷新…': 'Refreshing…',
    '正在扫描并核对…': 'Scanning and reconciling…',
    '扫描本地图库与云端并重新核对清单': 'Scan local library & Google Photos and reconcile queues',
    '请先挂载图库目录或登录 Google': 'Mount a library folder or sign in to Google first',
    '请先挂载图库目录或登录 Google 账号': 'Mount a library folder or sign in to Google first',
    '正在刷新，稍候…': 'Refreshing, please wait…',
    '重新扫描本地图库与 Google 云端，并重新核对上传与下载清单': 'Rescan local library and Google Photos cloud, then reconcile queues',
    '已核对完成': 'Reconciled',
    '本地与云端已核对': 'Local library & Google Photos reconciled',
    '① 本地图库': '① Local Library',
    '① 群晖图库': '① Synology Library',
    '② Google 云端': '② Google Cloud',
    '③ 待传 / 待下清单': '③ Upload / Download Queue',
    '已索引': 'Indexed',
    '待扫描': 'Pending Scan',
    '未挂载': 'Not Mounted',
    '仅本地扫描': 'Local scan only',
    '点击右上角刷新索引': 'Click Refresh Index above',
    '请挂载 /library 目录': 'Mount folders to /library',
    '本地图库索引': 'Local Library Index',
    '扫描本地图库': 'Scan Local Library',
    '请先挂载图库目录': 'Mount a library folder first',
    '请先在 compose.yaml 挂载 /library 图库目录': 'Mount library folders under /library in compose.yaml first',
    '待刷新': 'Needs Refresh',
    '未配置': 'Not Configured',
    '已同步': 'Synced',
    '未登录': 'Not Signed In',
    '拉取中': 'Syncing',
    '已核对': 'Reconciled',
    '索引未完成': 'Index Incomplete',
    '正在补算索引': 'Reconciling',
    '正在补算索引…': 'Calculating…',
    '待核对': 'Pending Check',
    '等待前两步完成': 'Waiting for previous steps',
    '去设置': 'Settings',
    '未配置群晖': 'Synology not configured',
    '未登录账号或索引': 'Not signed in or unindexed',
    '群晖索引': 'Synology Index',
    'Google 云端索引': 'Google Cloud Index',
    '同步索引': 'Sync Index',
    '刷新中': 'Refreshing',
    '正在估算剩余时间…': 'Estimating time remaining…',
    '预计剩余 约 30 秒内': 'Est. remaining: < 30s',
    '双向核对中…': 'Reconciling…',
    '未登录 Google 账号': 'Google account not signed in',
    '照片和视频': 'Photos & Videos',
    '已在 Google': 'In Google Photos',
    '待上传': 'To Upload',
    '等待核算完成解锁': 'Unlocks once indexing finishes',
    '点击右上角刷新索引': 'Click Refresh Index above',
    '请先在设置中配置': 'Configure in Settings first',
    '已配对': 'Paired',
    '本地重复': 'Local Duplicates',
    '统计说明': 'Statistics Guide',
    '查看统计说明': 'View statistics guide',
    '不上传 / 失败': 'Excluded / Failed',
    '全部未删除物理文件，Live Photo 的静态图与短视频各计 1 个': 'All non-deleted physical files; each Live Photo counts as 2 files (still + video)',
    '已上传成功或云端对账命中的文件数，左侧圆环为其占有效文件（扣除本地重复、已跳过与已忽略）的百分比': 'Files already uploaded or matched in Google Photos; the ring shows coverage of valid files (excluding local duplicates, skipped, and ignored)',
    '主数字为尚未上传成功的总文件数（含失败待重试），副文案项数为实际任务单元数（同样包含失败待重试项，Live Photo 合并为 1 组）': 'Main figure is total files not yet uploaded (including failed retries); sub-label shows actual task units (also including failed retries, with Live Photo pairs merged as one unit)',
    '主数字为全库已配对动态照片组数，待传含双方均未传及仅短视频待补传': 'Main figure is total Live Photo pairs; pending includes full pairs and video-only completions',
    'SHA1 相同的本地副本只上传主副本，其余自动跳过': 'Files sharing an identical SHA1 upload only once; duplicates are skipped automatically',
    '存在上传失败时显示红色失败数，失败为 0 时显示被目录或格式排除的文件数': 'Shows failed uploads in red when > 0, or excluded files by folder/type when failures are 0',
    '只传一份': 'Upload one copy',
    '上传失败': 'Upload Failed',
    '下次自动重试': 'Retried next run',
    '不上传': 'Excluded',
    '按目录/格式排除': 'By folder/format',
    '当前任务': 'Active Tasks',
    '挂载目录': 'Mounted Folders',
    '来自 Docker 只读挂载': 'From Docker :ro mounts',
    '只读': 'Read-only',
    '可写': 'Writable',
    '云端下载目录': 'Cloud Download Dir',
    '还没有文件': 'No files yet',
    '没有挂载相册': 'No photo folders mounted',
    '没有挂载任何相册': 'No photo folders mounted',
    '没有挂载任何相册：在 compose.yaml 的 volumes 里把群晖 Photos 目录挂到 /library 下。': 'No photo folders mounted: mount Synology Photos folders under /library in compose.yaml volumes.',
    '状态': 'Status',
    '24 小时日志': '24h Logs',
    '尚未同步': 'Never synced',
    '等待对账就绪': 'Waiting for reconciliation',

    // Sync phases
    '登录群晖': 'Signing in to Synology',
    '读取目录': 'Reading folders',
    '同步文件': 'Scanning files',
    '同步相册': 'Syncing albums',
    '配对 Live Photo': 'Pairing Live Photos',
    '比对重复': 'Deduplicating',
    '计算哈希': 'Hashing SHA1',
    '双向核对': 'Reconciling',
    '双向核对中': 'Reconciling',
    '刷新索引中': 'Refreshing Index',
    '正在刷新并核对最新索引…': 'Refreshing & reconciling latest index…',
    '正在刷新并核对最新索引，完成后将自动开始上传…': 'Refreshing & reconciling index before starting upload…',
    '正在刷新并核对最新索引，完成后将自动开始下载…': 'Refreshing & reconciling index before starting download…',
    '登录群晖中': 'Signing in',
    '读取目录中': 'Reading folders',
    '同步文件中': 'Scanning files',
    '同步相册中': 'Syncing albums',
    '配对 Live Photo中': 'Pairing Live Photos',
    '比对重复中': 'Deduplicating',
    '计算哈希中': 'Hashing SHA1',
    '登录群晖中…': 'Signing in…',
    '读取目录中…': 'Reading folders…',
    '同步文件中…': 'Scanning files…',
    '同步相册中…': 'Syncing albums…',
    '配对 Live Photo中…': 'Pairing Live Photos…',
    '比对重复中…': 'Deduplicating…',
    '计算哈希中…': 'Hashing SHA1…',
    '同步索引中': 'Syncing index',
    '同步索引中…': 'Syncing index…',
    '云端索引': 'Cloud Index',
    '出错': 'Error',
    '读取索引来源': 'Loading index source',
    '正在拉取云端索引': 'Fetching cloud index',
    '写入数据库并对账': 'Writing DB & reconciling',

    // Upload view & controls
    '勾选要上传的文件夹，把还没进 Google 的照片传上去。没勾选的只保留索引、不上传。': 'Select folders to upload missing photos to Google Photos. Unchecked folders stay indexed locally only.',
    '同步群晖索引': 'Sync Synology Index',
    '可选增强': 'Optional',
    '不配置也可通过挂载目录完成扫描、上传与下载；配置后解锁：按 NAS 相册分组、30 秒轻量变动监听、HEIC 快速缩略图。': 'Scanning, uploading, and downloading work with mounted folders alone. Configure to unlock: NAS album grouping, 30s lightweight change detection, and fast HEIC thumbnails.',
    '直接放根目录 / 全部放进一个相册 / 按 NAS 相册分组（按 NAS 相册需配置群晖 Photos）': 'Put all in root / single album / group by NAS album (NAS albums require optional Synology Photos)',
    '验证中…': 'Verifying…',
    '正在验证凭据（若走代理请稍候）…': 'Verifying credentials (may take a moment via proxy)…',
    '同步中…': 'Syncing…',
    '上传设置': 'Upload Settings',
    '任务进行中，设置已锁定': 'Locked while transfer is running',
    '上传或下载进行中，暂不可修改设置': 'Cannot edit settings while a transfer is active',
    '上传或下载进行中，暂不可修改上传与下载设置': 'Cannot edit upload/download settings while a transfer is active',
    '上传或下载进行中，暂不可修改上传目录': 'Cannot change upload folders while a transfer is active',
    '时段格式不正确，或开始与结束时间不能相同': 'Invalid time window or identical start/end times',
    '开始': 'Started',
    '模式': 'Mode',
    '进度': 'Progress',
    'Live 视频': 'Live Video',
    '下载目录不可写': 'Download dir not writable',
    '剩余空间不足，已停止写入': 'Low disk space, stopped',
    '不可写': 'Read-only / not writable',
    '按下方频率轻量探测群晖 Photos 变更，变更后自动增量对账': 'Lightly checks Synology Photos for changes at this interval and reconciles automatically',
    '根据浏览器自动选择默认语言；可随时切换中文或英文': 'Defaults to browser language; switch between 中文 and English anytime',
    '请先在「设置 › 群晖 Photos」填写地址和账号': 'Enter Synology URL and account under Settings › Synology Photos first',
    '已有上传或下载任务在进行中': 'Another upload or download task is active',
    '上传进行中，暂不可开始下载': 'Upload in progress; download disabled',
    '云端下载进行中，暂不可开始上传': 'Download in progress; upload disabled',
    '相册': 'Album',
    '直接放根目录 / 全部放进一个相册 / 按 NAS 相册分组': 'Root library / Single album / By NAS albums',
    '直接放根目录': 'Google Photos Root',
    '全部放进一个相册': 'All into One Album',
    '按 NAS 相册分组': 'Group by NAS Albums',
    'Google 相册根目录': 'Google Photos Root',
    '根目录（没填相册名）': 'Root (album name empty)',
    '相册名': 'Album Name',
    '留空则放根目录；相册不存在会自动新建，已存在则直接加入': 'Leave blank for root; creates album if missing',
    '例如 家庭照片': 'e.g. Family Photos',
    '并发线程': 'Threads',
    '同时上传几个文件。Google 相册提交有并发锁，过高易触发 409 冲突重试，推荐 4–8。': 'Concurrent upload workers. Google Photos commits lock per account; 4–8 is recommended to avoid 409 retries.',
    '计算哈希': 'Hashing',
    '查重中': 'Checking',
    '提交中': 'Committing',
    '加入相册': 'Adding to album',
    '配对中': 'Pairing',
    '准备中': 'Preparing',
    '包含视频': 'Include Videos',
    '照片之外的视频也一起上传': 'Upload video files alongside photos',
    '静态图和短视频配对上传，Google 里仍是一张动态照片': 'Pair still + short video as one Motion/Live Photo',
    '自动上传': 'Auto Upload',
    '索引完成后自动开始上传': 'Automatically start uploading once indexing finishes',
    '上传时段': 'Upload Window',
    '上传目录': 'Upload Folders',
    '勾选要上传的文件夹（连续操作 3 秒后自动核算）': 'Select folders to include in upload',
    '勾选要上传的文件夹': 'Select folders to upload',
    '图库文件': 'Library Files',
    '失败': 'Failed',
    '重复': 'Duplicates',
    '搜索文件名': 'Search filename',
    '整个图库': 'Entire Library',
    '已在 Google': 'In Google',
    '已跳过': 'Skipped',
    '已忽略': 'Ignored',
    '运行记录': 'Run History',
    '还没有运行记录': 'No run history yet',
    '真实': 'Real',
    '模拟': 'Simulate',
    '失败项': 'Failures',
    '日志': 'Logs',
    '没有失败项': 'No failed items',
    '项目': 'Item',
    '错误': 'Error',
    '次数': 'Attempts',
    '队列里没有待上传的项目': 'No items queued for upload',
    '没有待下载的项目': 'No items queued for download',
    '开始上传': 'Start Upload',
    '开始下载': 'Start Download',
    '暂停': 'Pause',
    '继续': 'Resume',
    '停止': 'Stop',
    '正在停止…': 'Stopping…',
    '已有': 'Existing',
    '跳过': 'Skipped',
    '成功': 'Succeeded',
    '同步云端索引中': 'Syncing Cloud Index',
    '正在对账云端索引…': 'Reconciling cloud index…',
    '正在核对 Google 云端索引…': 'Reconciling Google Photos index…',
    '核对云端中': 'Reconciling Cloud',
    '上传前正在拉取 Google 云端索引并跳过已上传文件…': 'Fetching Google cloud index to skip already-uploaded photos…',
    '已到上传时段外，任务暂停；回到时段内会自动继续。': 'Outside upload window; paused until window resumes.',
    '已到下载时段外，任务暂停；回到时段内会自动继续。': 'Outside download window; paused until window resumes.',
    '时段外自动暂停': 'Paused outside window',
    '请先配置群晖与账号': 'Configure Synology & Google first',
    '等待中…': 'Waiting…',
    '文件': 'File',
    '大小': 'Size',
    '说明': 'Details',
    '没有符合条件的文件': 'No matching files',
    '没有符合条件的项目': 'No matching items',
    '已修改，会重新上传': 'Modified, will re-upload',
    '重试': 'Retry',
    '恢复待传': 'Re-queue',
    '恢复': 'Restore',
    '忽略': 'Ignore',
    '上一页': 'Prev',
    '下一页': 'Next',
    '选择上传': 'Include in upload',
    '取消上传': 'Exclude from upload',
    '全部不上传': 'Exclude All',
    '整个图库都不上传？之后可以在上传页重新勾选。': 'Exclude the entire library from upload? You can re-enable folders anytime.',
    '仍要勾选': 'Include Anyway',
    '已记录范围变更…': 'Folder selection updated…',
    '已记录范围变更，3 秒后自动核算…': 'Scope change queued…',
    '正在补算索引…': 'Recalculating index…',
    '已恢复待传': 'Marked pending',
    '已忽略': 'Ignored',
    '已恢复': 'Restored',
    '已开始上传': 'Upload started',
    '已开始模拟上传': 'Simulated upload started',
    '已开始真实下载': 'Download started',
    '已开始模拟下载': 'Simulated download started',
    '已暂停': 'Paused',
    '已继续': 'Resumed',
    '正在停止': 'Stopping…',
    '停止当前上传？已经传完的不会回滚。': 'Stop the current upload? Uploaded photos will remain on Google Photos.',
    '停止当前下载？已经写入的文件会保留。': 'Stop the current download? Completed files will be kept.',
    '已开始重试': 'Retry started',
    '已设为全天不限': 'Set to 24/7',
    '已清除日期范围': 'Date range cleared',
    '开始和结束时间不能相同': 'Start and end time cannot be the same',
    '开始日期不能晚于结束日期': 'Start date cannot be later than end date',
    '请补全结束时间，否则仍按全天不限生效': 'Set an end time, otherwise 24/7 applies',
    '请补全开始时间，否则仍按全天不限生效': 'Set a start time, otherwise 24/7 applies',

    // Download view
    '把 Google Photos 里还没有的照片拉回 NAS。只写新文件，不覆盖、不删除。': 'Download cloud photos not yet in your NAS. Writes new files only; never overwrites or deletes.',
    '刷新中…': 'Refreshing…',
    '请先登录 Google 账号': 'Sign in to Google Photos first',
    '还没有索引，点「刷新索引」拉取云端列表。': 'No cloud index yet — click Refresh Index to fetch.',
    '下载设置': 'Download Settings',
    '目标目录': 'Target Directory',
    '相册': 'Album',
    '全部相册': 'All Albums',
    '同时下载几个文件。网络不稳时调低。': 'Concurrent download workers. Lower if unstable.',
    '日期范围': 'Date Range',
    '自动下载': 'Auto Download',
    '云端索引完成后在允许时段内自动下载（上传优先，磁盘空间不足时自动跳过）': 'Auto-download after cloud indexing finishes within window (upload takes priority; skips if disk is low)',
    '下载时段': 'Download Window',
    '目录结构': 'Folder Layout',
    '下载回来的文件在「下载目录」里怎么分文件夹：按年月（2026/01）／全部平铺': 'How downloaded files are organized: Year/Month (2026/01) or Flat',
    '按年月分文件夹': 'By Year / Month',
    '全部放一层': 'Flat (single folder)',
    '校验 SHA1': 'Verify SHA1',
    '写入后重新计算哈希，确认文件完整': 'Re-hash after writing to ensure file integrity',
    '最低保留空间 (GB)': 'Min Free Space (GB)',
    '目标磁盘剩余空间低于该值时自动暂停下载并告警；0 = 不限制': 'Auto-pause downloads & alert when free space drops below this; 0 = unlimited',
    '云端索引路径': 'Cloud Index Path',
    'Google Photos 离线索引 JSON 路径；留空用默认值': 'Offline Google Photos index JSON path; blank = default',
    '默认路径': 'Default path',
    '待下载': 'Pending Download',
    '已下载': 'Downloaded',
    '疑似重复': 'Probable Dup',
    '本地已有': 'Already Local',
    '拍摄日期': 'Taken',
    '仍要下载': 'Download Anyway',
    '待下载 正在核对疑似重复文件…': 'Pending · Checking duplicates…',
    '待下载 待核对': 'Pending · Needs reconcile',
    'Google 相册直连': 'Google Photos Direct',
    '本地索引文件': 'Local JSON Index',
    '外部 gpmc': 'External gpmc',
    '已开始刷新索引': 'Index refresh started',
    '已开始刷新云端': 'Cloud refresh started',
    '已开始刷新群晖': 'Synology refresh started',
    '无法加载预览': 'Failed to load preview',

    // Settings view
    '改完立即生效，不需要重启。': 'Changes take effect immediately without restarting.',
    'Google 账号': 'Google Account',
    '群晖 Photos': 'Synology Photos',
    '网络': 'Network',
    '邮件通知': 'Email Alerts',
    '安全': 'Security',
    '还没有登录 Google 账号': 'No Google account signed in',
    '切换': 'Switch',
    '登录新账号': 'Sign In',
    '立即同步 Google 相册索引': 'Sync Google Photos Index',
    '获取 Google 登录凭据': 'Get Google Login Token',
    '打开 Google 登录页 ↗': 'Open Google Sign-In ↗',
    '在打开的页面中登录要添加的 Google 账号并点「同意」。': 'Sign in with your Google account in the new tab and click Agree.',
    '粘贴 oauth_token（oauth2_4/...）或完整凭据串': 'Paste oauth_token (oauth2_4/...) or full credentials',
    '登录': 'Sign In',
    '凭据由 gotohp 保存在本地配置，加密落盘（enc:v1），不写入数据库和日志；登录成功后不会自动上传。': 'Credentials are stored encrypted on disk (enc:v1), never logged or placed in SQLite; signing in will not auto-start uploads.',
    '先粘贴凭据': 'Paste credentials first',
    '只允许一个 Google 账号，请先退出': 'Only one Google account is allowed; sign out first',
    '请先退出当前账号': 'Please sign out of the current account first',
    '已登录': 'Signed in',
    '已登录 Google 账号': 'Signed in to Google Account',
    '已退出': 'Signed out',
    '已开始同步 Google 相册索引': 'Google Photos index sync started',
    '自动刷新': 'Auto-Refresh',
    '仅手动刷新': 'Manual only',
    '云端仅手动': 'Cloud: Manual',
    '群晖仅手动': 'Synology: Manual',
    '本地仅手动': 'Local: Manual',
    '自动刷新云端索引': 'Auto-Refresh Cloud Index',
    '定时拉取 Google 相册增量并核对；有上传/下载任务进行中会自动顺延': 'Periodically fetches Google Photos deltas and reconciles; defers while transfers are running',
    '由「自动下载」托管（每 6 小时）': 'Managed by Auto Download (every 6h)',
    '每 1 小时': 'Every 1 hour',
    '每 6 小时（推荐）': 'Every 6 hours (Recommended)',
    '每 12 小时': 'Every 12 hours',
    '每 24 小时': 'Every 24 hours',

    '群晖地址': 'Synology URL',
    'Photos 所在的 NAS，通常是 5000 端口': 'NAS URL running Synology Photos (usually port 5000)',
    '例如 http://192.168.1.10:5000': 'e.g. http://192.168.1.10:5000',
    '账号': 'Account',
    '建议单独建一个只读账号，只用于读取索引': 'Recommend a dedicated read-only user for indexing',
    'Photos 账号': 'Photos account',
    '密码': 'Password',
    '加密保存在本数据库；页面不回显、日志不记录': 'Encrypted in DB; never echoed or logged',
    '已设置，留空不变': 'Set (leave blank to keep)',
    '两步验证码': 'OTP / 2FA Code',
    '账号开启 OTP 时填写；用一次后建议清除': 'If 2FA is enabled; clear after one-time login',
    '6 位验证码': '6-digit code',
    '自动检测变动': 'Auto-Detect Changes',
    '由「自动上传」自动托管启用': 'Managed by Auto Upload',
    '本地图库': 'Local Library',
    '核心': 'Core',
    '纯本地目录扫描': 'Local folder scan',
    '群晖 API 增强': 'Synology API enhanced',
    '图库索引': 'Library Index',
    '直接读取 Docker 挂载的 /library 目录完成扫描、SHA1 去重、Live Photo 配对与上传/下载，无需群晖账号。': 'Reads mounted /library folders for scanning, SHA1 deduplication, Live Photo pairing, uploading & downloading — no Synology account required.',
    '按下方频率检查变动，新增或修改后自动增量索引': 'Checks for new or modified photos at the interval below and updates the index incrementally',
    '已配群晖时走轻量 API 支持 30 秒实时探测；未配群晖时走本地目录巡检（自动不低于 5 分钟），选择较长间隔可帮助 NAS 硬盘休眠；开启「自动上传」且设有时段时，时段外自动暂停探测': 'Uses lightweight Synology API (down to 30s) when configured, or local folder walk (clamped >= 5m) otherwise; longer intervals let HDDs sleep, and Auto Upload pauses outside the Upload Window',
    '同步只更新本地索引，绝不移动或删除磁盘文件；不完整扫描不会误标为已删除。启用群晖 Photos 时会额外同步「群晖相册」（指 Synology Photos 内创建的虚拟相册，非磁盘文件夹）。': 'Sync only updates the local index without touching disk files; partial scans never mark assets deleted. When Synology Photos is enabled, it also syncs "Synology albums" (virtual albums created inside Synology Photos, not disk folders).',
    '外观与语言': 'Appearance & Language',
    '外观主题': 'Theme',
    '支持跟随系统自动切换，或手动固定为浅色／深色模式': 'Follow system preference automatically, or lock to light or dark mode',
    '跟随系统': 'System',
    '浅色': 'Light',
    '深色': 'Dark',
    '已切换主题': 'Theme updated',
    '不配置也能完整使用上传与下载；仅在需要以下 3 项增强体验时配置：① 按 NAS 相册分组上传 ② 30 秒轻量 API 变动监听（更省硬盘） ③ 群晖预生成缩略图（HEIC 预览更快）。': 'Optional enhancement: upload and download work without Synology login. Configure only for: ① Match NAS Albums upload ② 30s lightweight API watch ③ Fast HEIC thumbnails via Synology.',
    '启用群晖 Photos': 'Enable Synology Photos',
    '已登录': 'Signed In',
    '注销': 'Sign Out',
    '登录中…': 'Signing in…',
    '登录失败': 'Sign in failed',
    '群晖 Photos 登录成功': 'Synology Photos signed in',
    '群晖登录失败': 'Synology sign in failed',
    '已注销群晖账号': 'Synology account signed out',
    '确定注销当前群晖 Photos 账号？注销后将切换为本地目录扫描模式。': 'Sign out of Synology Photos? Switching back to local folder scanning.',
    '已设置，留空沿用': 'Set (leave blank to reuse)',
    '账号开启 OTP 时填写；登录成功后自动清空': 'If 2FA is enabled; cleared automatically on login',
    '关闭时仅使用本地目录扫描并自动将检测频率降级为最低 5 分钟；保留已填账号信息方便随时开启': 'When off, falls back to local folder scans (clamped >= 5m); saved credentials are preserved',
    '已关闭群晖 Photos，检测频率降级为每 5 分钟': 'Synology Photos disabled; check interval downgraded to 5m',
    '检测频率': 'Check Interval',
    '选择「仅手动刷新」或较长间隔可减少轮询，帮助 NAS 硬盘休眠；开启「自动上传」且设有时段时，时段外自动暂停探测': 'Choose Manual Only or a longer interval to let NAS drives sleep; pauses outside Upload Window when Auto Upload is on',
    '仅手动刷新（不自动轮询）': 'Manual only (no polling)',
    '每 30 秒（实时）': 'Every 30s (Realtime)',
    '每 5 分钟（均衡）': 'Every 5m (Balanced)',
    '每 15 分钟（节能）': 'Every 15m (Power Save)',
    '每 30 分钟（休眠友好）': 'Every 30m (Sleep Friendly)',
    '已设为仅手动刷新': 'Set to manual refresh only',
    '索引': 'Index',
    '还没有同步过': 'Never synced',
    '测试连接': 'Test Connection',
    '立即同步群晖索引': 'Sync Synology Index',
    '请先填写群晖地址和账号': 'Enter Synology URL and account first',
    '连接成功': 'Connected',
    '连接失败': 'Failed',
    '群晖连接正常': 'Synology connection OK',
    '已开始同步索引': 'Index sync started',
    '已取消索引扫描': 'Index scan canceled',
    '已取消云端索引同步': 'Cloud index sync canceled',
    '同步只更新索引和相册分组，不移动、不删除磁盘文件；索引不完整时不会把资产标记为已删除。缩略图也通过这个账号读取。': 'Sync only updates the index & album groups without touching disk files; partial scans never mark assets deleted. Thumbnails also use this account.',
    '上次同步失败': 'Last Sync Failed',

    '启用代理': 'Enable Proxy',
    '关闭时直连，保留下面的代理地址方便随时切回': 'Direct connection when off; keeps your proxy URL saved',
    '代理地址': 'Proxy URL',
    '访问 Google 时使用，例如 http://127.0.0.1:7890；含账号密码的代理会加密保存，日志里自动打码': 'Used for Google access, e.g. http://127.0.0.1:7890; credentials are encrypted and masked in logs',
    '留空 = 直连': 'Blank = Direct',
    '测试': 'Test',
    '上传限速': 'Upload Speed Limit',
    '0 = 不限；限制上传总带宽，修改后实时生效（上传中也可随时调整）': '0 = unlimited; caps total upload bandwidth immediately (live-adjustable)',
    '下载限速': 'Download Speed Limit',
    '0 = 不限；同时平滑下载带宽与写盘速率，修改后实时生效（下载中也可随时调整）': '0 = unlimited; smooths download & disk write rate immediately (live-adjustable)',
    '告警也走代理': 'Send Alerts via Proxy',
    '开启代理时，邮件告警也通过同一个代理发送': 'Route SMTP alerts through the configured proxy when enabled',

    '启用邮件': 'Enable Email',
    '任务完成、失败或认证异常时发送邮件通知': 'Send email alerts on completion, failure, disk low, or auth expiry',
    'SMTP 服务器': 'SMTP Server',
    '例如 smtp.qq.com': 'e.g. smtp.qq.com',
    '端口': 'Port',
    'SSL 通常是 465': 'SSL is usually 465',
    'SMTP 账号': 'SMTP Username',
    '发件邮箱': 'Sender email address',
    'SMTP 密码': 'SMTP Password',
    '授权码，加密保存': 'App password / auth token (stored encrypted)',
    '授权码': 'App password',
    '收件人': 'Recipients',
    '多个用逗号分隔': 'Comma-separated email addresses',
    '免打扰时段': 'Quiet Hours',
    '留空 = 不限制；例如 23:00-08:00（关键认证失败仍会发送）': 'Blank = always notify; e.g. 23:00-08:00 (critical alerts still send)',
    '测试邮件': 'Send Test Email',
    '邮件：没有返回结果': 'Email: no response returned',

    '页面访问密码': 'Console Password',
    '由环境变量管理，页面不能修改': 'Managed by env var',
    '已启用': 'Enabled',
    '未设置': 'Not Set',
    '未启用登录保护': 'Auth Disabled',
    '环境变量': 'Env Var',
    '修改密码': 'Change Password',
    '设置密码': 'Set Password',
    '退出登录': 'Sign Out',
    '恢复初始设置': 'Reset Settings',
    '将页面设置恢复为默认值；不影响照片索引、上传记录、Google 账号和登录密码': 'Restore default settings; preserves index, history, Google account, and password',
    '初始化容器': 'Factory Reset Container',
    '清空所有配置、照片索引、上传/下载记录、日志、Google 账号与网页登录密码，回到首次启动状态；绝不改动或删除 NAS 磁盘上的任何照片文件': 'Wipe all config, index, run history, logs, Google account & login password cleanly; NEVER modifies or deletes NAS files',
    '当前密码': 'Current password',
    '新密码（至少 6 位）': 'New password (min 6 chars)',
    '保存密码': 'Save Password',
    '密码已保存': 'Password saved',
    '容器已初始化': 'Container factory-reset complete',
    '已恢复初始设置': 'Default settings restored',
    '已清除': 'Cleared',
    '清除这项密钥？': 'Clear this secret?',
    '清除已保存的两步验证码？验证码只用一次，登录成功后应清除。': 'Clear saved OTP code? It is single-use.',
    '清除已保存的邮箱授权码？': 'Clear saved SMTP password?',
    '恢复所有页面设置为默认值？群晖、代理、告警配置和上传范围将重置；已索引照片、上传记录、Google 账号和登录密码不受影响。': 'Reset all settings to defaults? Synology, proxy, alert config and upload scope reset; photo index & Google login remain intact.',
    '确认彻底初始化容器？将清空全部配置、索引、运行记录、日志、Google 账号与网页登录密码（不影响 NAS 磁盘上的任何照片文件），完成后将回到初始引导状态。': 'Factory reset container? Clears all settings, index, runs, logs, Google account, and web password (NAS files are untouched), returning to initial setup.',
    '确认初始化': 'Confirm Reset',

    '运行环境': 'Runtime Environment',
    '只读，来自环境变量': 'Read-only from environment variables',
    '图库根目录': 'Library Root',
    '图库只读核验': 'Read-Only Mount Check',
    '未检测到挂载目录': 'No mounts detected',
    '下载目录': 'Download Directory',
    '下载磁盘空间': 'Download Disk Free',
    '云端索引文件': 'Cloud Index File',

    '全部来源': 'All Sources',
    '群晖': 'Synology',
    '云端': 'Cloud',
    '系统': 'System',
    '搜索日志': 'Search logs',
    '刷新': 'Refresh',
    '导出': 'Export',
    '清空': 'Clear',
    '没有日志': 'No logs',
    '清除筛选': 'Clear Filter',
    '清空所有日志记录？已运行的任务记录和文件状态不受影响。': 'Clear all log entries? Run history and file states are preserved.',
    '清空日志': 'Clear Logs',
    '已清空日志': 'Logs cleared',
    '信息': 'Info',
    '警告': 'Warn',
    '调试': 'Debug',
    '同步': 'Monitor',
    '告警': 'Alert',
    '严重': 'Critical',

    // Backend readiness exact strings
    '未挂载任何图库目录，请在 compose.yaml 挂载 /library': 'No library folders mounted; mount /library in compose.yaml',
    '请先在「设置」中配置群晖 Photos': 'Configure Synology Photos in Settings first',
    '正在核算上传清单：群晖同步中，完成后解锁': 'Calculating upload queue: Synology index syncing…',
    '正在核算上传清单：本地图库扫描中，完成后解锁': 'Calculating upload queue: scanning local library…',
    '请先点击「刷新索引」完成群晖图库索引': 'Click Refresh Index to scan your Synology library',
    '请先点击「刷新索引」扫描本地图库': 'Click Refresh Index to scan your local library',
    '上传范围已调整，正在重新核算清单…': 'Upload scope changed; recalculating queue…',
    '正在核算上传清单：Google 云端索引刷新中，完成后解锁': 'Calculating upload queue: Google Photos index refreshing…',
    '请先点击「刷新索引」完成 Google 云端索引与核对': 'Click Refresh Index to sync & reconcile Google Photos',
    'Google 云端索引刷新中，完成后解锁': 'Google Photos index refreshing; unlocks when finished',
    '请先登录 Google 账号或导入云端索引': 'Sign in to Google Photos or configure a cloud index JSON first',
    '请先点击「刷新索引」刷新 Google 云端索引': 'Click Refresh Index to fetch Google Photos index',
    '群晖索引同步中，完成后再核对下载清单': 'Synology index syncing; download queue reconciles next',
    '本地图库扫描中，完成后再核对下载清单': 'Local library scanning; download queue reconciles next',
    '请先完成群晖图库索引，避免重复下载本地已有照片': 'Complete Synology index first to avoid re-downloading existing photos',
    '请先扫描本地图库，避免重复下载本地已有照片': 'Scan local library first to avoid re-downloading existing photos',
    '账号信息已锁定（需先注销才可修改）': 'Account locked (log out to edit)',
    '已登录锁定，注销后可修改': 'Locked while signed in; log out to edit',
    '加密保存在本数据库；已登录锁定': 'Encrypted in local DB; locked while signed in',
    '已加密保存（已锁定）': 'Encrypted & saved (locked)',
    '任务或索引进行中，暂不可注销群晖账号': 'Cannot log out of Synology while a transfer or index scan is running',
    '任务或索引进行中，暂不可关闭群晖 Photos': 'Cannot disable Synology Photos while a transfer or index scan is running',
    '任务或索引进行中，暂不可登录或切换群晖账号': 'Cannot sign in to Synology while a transfer or index scan is running',
    '群晖 Photos 已登录，请先注销后再修改账号信息': 'Synology Photos is signed in; log out before editing credentials',
    '群晖 Photos 已登录，请先注销后再切换账号': 'Synology Photos is signed in; log out before switching accounts',
    '账号信息已锁定，注销后可修改': 'Account locked; sign out to edit',
    '已刷新本地图库；未登录 Google 账号，云端索引未刷新': 'Local library refreshed; Google index skipped because no account is signed in',
    '正在完成最后核对…': 'Finishing final checks…',
    '正在估算速率…': 'Estimating speed…',
    '项': 'items'
  };

  function formatDurSec(s) {
    s = Math.max(0, Math.round(Number(s || 0)));
    if (LANG === 'en') {
      if (s < 60) return s + 's';
      if (s <= 5400) return Math.max(1, Math.round(s / 60)) + 'm';
      return (s / 3600).toFixed(1) + 'h';
    }
    if (s < 60) return s + ' 秒';
    if (s <= 5400) return Math.max(1, Math.round(s / 60)) + ' 分钟';
    return (s / 3600).toFixed(1) + ' 小时';
  }

  function trDurPhrase(d) {
    return String(d || '').replace(/约\s*/g, '~')
      .replace(/(\d+)\s*秒内/g, '< $1s')
      .replace(/(\d+)\s*秒/g, '$1s')
      .replace(/(\d+)\s*分钟/g, '$1m')
      .replace(/([0-9.]+)\s*小时/g, '$1h');
  }

  function trSingle(s) {
    if (!s) return s;
    if (Object.prototype.hasOwnProperty.call(EXACT, s)) return EXACT[s];

    var m;
    if ((m = s.match(/^预计剩余\s+(.+)$/))) return 'ETA ' + trDurPhrase(m[1]);
    if ((m = s.match(/^已用\s+(.+)$/))) return 'Elapsed ' + trDurPhrase(m[1]);
    if ((m = s.match(/^双向核对中（(\d+)\/(\d+)）$/))) return 'Reconciling (' + m[1] + '/' + m[2] + ')';
    if ((m = s.match(/^正在核算上传清单：群晖同步中（预计剩余\s+(.+)）$/))) return 'Calculating upload queue: Synology syncing (ETA ' + trDurPhrase(m[1]) + ')';
    if ((m = s.match(/^正在核算上传清单：本地图库扫描中（预计剩余\s+(.+)）$/))) return 'Calculating upload queue: scanning local library (ETA ' + trDurPhrase(m[1]) + ')';
    if ((m = s.match(/^正在核算上传清单：云端索引刷新中（预计剩余\s+(.+)）$/))) return 'Calculating upload queue: Cloud syncing (ETA ' + trDurPhrase(m[1]) + ')';
    if ((m = s.match(/^正在核算上传清单：还有\s+(\d+)\s+个文件待计算校验值，完成后解锁$/))) return 'Hashing ' + m[1] + ' files before upload unlocks';
    if ((m = s.match(/^还有\s+(\d+)\s+个文件未计算校验值，请点击「刷新索引」继续$/))) return m[1] + ' files unhashed; click Refresh Index to resume';
    if ((m = s.match(/^Google 云端索引刷新中（预计剩余\s+(.+)），完成后解锁$/))) return 'Cloud index syncing (ETA ' + trDurPhrase(m[1]) + '); unlocks when done';

    if ((m = s.match(/^待上传\s+(.+)\s+项$/))) return m[1] + ' to upload';
    if ((m = s.match(/^待下载\s+(.+)\s+项$/))) return m[1] + ' to download';
    if ((m = s.match(/^待上传\s+(.+)$/))) return 'To upload: ' + trSingle(m[1]);
    if ((m = s.match(/^待下载\s+(.+)$/))) return 'To download: ' + trSingle(m[1]);
    if ((m = s.match(/^(.+)\s+项待上传$/))) return m[1] + ' to upload';
    if ((m = s.match(/^(.+)\s+待上传$/))) return m[1] + ' to upload';
    if ((m = s.match(/^(.+)\s+已在 Google$/))) return m[1] + ' in Google';
    if ((m = s.match(/^(.+)\s+项云端$/))) return m[1] + ' in cloud';
    if ((m = s.match(/^(.+)\s+项$/))) return m[1] + ' items';
    if ((m = s.match(/^(.+)\s+组待传$/))) return m[1] + ' pairs queued';
    if ((m = s.match(/^(.+)\s+组\s+Live Photo$/))) return m[1] + ' Live Pairs';
    if ((m = s.match(/^(.+)\s+已跳过\s*·\s*(.+)\s+已忽略$/))) return m[1] + ' skipped · ' + m[2] + ' ignored';
    if ((m = s.match(/^(.+)\s+已跳过$/))) return m[1] + ' skipped';
    if ((m = s.match(/^(.+)\s+已忽略$/))) return m[1] + ' ignored';
    if ((m = s.match(/^(.+)\s+已下载$/))) return m[1] + ' downloaded';
    if ((m = s.match(/^已下载\s+(.+)$/))) return 'Downloaded ' + m[1];
    if ((m = s.match(/^(.+)\s+个文件$/))) return m[1] + ' files';
    if ((m = s.match(/^(.+)\s+个目录$/))) return m[1] + ' folders';
    if ((m = s.match(/^(.+)\s+个相册$/))) return m[1] + ' albums';
    if ((m = s.match(/^(.+)\s+个已映射$/))) return m[1] + ' mapped';
    if ((m = s.match(/^(.+)\/(.+)\s+目录$/))) return m[1] + '/' + m[2] + ' folders';
    if ((m = s.match(/^(\d+)\s+个图库目录$/))) return m[1] + ' library folders';
    if ((m = s.match(/^(\d+\/\d+)\s+个挂载目录只读$/))) return m[1] + ' mounts read-only';
    if ((m = s.match(/^这一层直接放着\s+(.+)\s+个文件$/))) return m[1] + ' loose files at this level';
    if ((m = s.match(/^哈希\s+(.+)$/))) return 'Hashed ' + m[1];
    if ((m = s.match(/^(.+)\s+线程$/))) return m[1] + ' threads';
    if ((m = s.match(/^并发线程\s+(\d+)$/))) return 'Threads: ' + m[1];
    if ((m = s.match(/^同步中（(.+)\s+项）…$/))) return 'Syncing (' + m[1] + ' items)…';
    if ((m = s.match(/^已拉取\s+(.+?)\s+项$/))) return 'Fetched ' + m[1] + ' items';
    if ((m = s.match(/^(.+)\s+项\/秒$/))) return m[1] + ' items/s';
    if ((m = s.match(/^(.+)\s+项\/分$/))) return m[1] + ' items/min';
    if ((m = s.match(/^每\s+(\d+)\s+秒$/))) return 'Every ' + m[1] + 's';
    if ((m = s.match(/^每\s+(\d+)\s+分钟$/))) return 'Every ' + m[1] + 'm';
    if ((m = s.match(/^群晖每\s+(\d+)\s+秒$/))) return 'Synology: every ' + m[1] + 's';
    if ((m = s.match(/^群晖每\s+(\d+)\s+分钟$/))) return 'Synology: every ' + m[1] + 'm';
    if ((m = s.match(/^本地每\s+(\d+)\s+秒$/))) return 'Local: every ' + m[1] + 's';
    if ((m = s.match(/^本地每\s+(\d+)\s+分钟$/))) return 'Local: every ' + m[1] + 'm';
    if ((m = s.match(/^云端每\s+(\d+)\s+分钟$/))) return 'Cloud: every ' + m[1] + 'm';
    if ((m = s.match(/^云端每\s+(\d+)\s+小时$/))) return 'Cloud: every ' + m[1] + 'h';
    if ((m = s.match(/^上次核对\s+(.+)$/))) return 'Last reconciled ' + m[1];
    if ((m = s.match(/^上次同步\s+(.+)$/))) return 'Last synced ' + m[1];
    if ((m = s.match(/^群晖相册\s+(.+)$/))) return 'Synology albums ' + m[1];
    if ((m = s.match(/^相册\s+(.+)$/))) return 'Albums ' + m[1];
    if ((m = s.match(/^资产\s+(.+)$/))) return 'Assets ' + m[1];
    if ((m = s.match(/^失败\s+(.+)$/))) return 'Failed ' + m[1];
    if ((m = s.match(/^失败：(.+)$/))) return 'Failed: ' + m[1];
    if ((m = s.match(/^相册「(.+)」$/))) return 'Album "' + m[1] + '"';
    if ((m = s.match(/^保存到\s+(.+)$/))) return 'Save to ' + m[1];
    if ((m = s.match(/^将在\s+(\d+)\s+秒后自动开始（也可点立即开始）$/))) return 'Auto-starting in ' + m[1] + 's (or start now)';
    if ((m = s.match(/^已就绪\s+(.+)\s+项，将在\s+(\d+)\s+秒后自动开始（也可点立即开始）$/))) return m[1] + ' ready, auto-starting in ' + m[2] + 's (or start now)';
    if ((m = s.match(/^(\d+)\s+秒后重试。$/))) return 'Retrying in ' + m[1] + 's.';
    if ((m = s.match(/^结束原因：(.+)$/))) return 'Stop reason: ' + trSingle(m[1]);
    if ((m = s.match(/^暂停原因：(.+)$/))) return 'Paused: ' + trSingle(m[1]);
    if ((m = s.match(/^运行 #(\d+) 的失败项$/))) return 'Run #' + m[1] + ' Failures';
    if ((m = s.match(/^运行 #(\d+) 没有日志$/))) return 'No logs for Run #' + m[1];
    if ((m = s.match(/^只看(上传|下载|)运行 #(\d+)$/))) return 'Filtered to ' + (m[1] === '下载' ? 'Download ' : m[1] === '上传' ? 'Upload ' : '') + 'Run #' + m[2];
    if ((m = s.match(/^第\s+(\d+)\s*\/\s*(\d+)\s+页$/))) return 'Page ' + m[1] + ' of ' + m[2];
    if ((m = s.match(/^共\s+(.+)\s+条(?:（最多显示\s+(.+)\s+条）)?$/))) return m[1] + ' entries' + (m[2] ? ' (cap ' + m[2] + ')' : '');
    if ((m = s.match(/^共\s+(.+)$/))) return m[1] + ' total';
    if ((m = s.match(/^(.+)\s+错误$/))) return m[1] + ' errors';
    if ((m = s.match(/^(.+)\s+警告$/))) return m[1] + ' warnings';
    if ((m = s.match(/^成功\s+(.+)$/))) return 'OK ' + m[1];
    if ((m = s.match(/^已有\s+(.+)$/))) return 'Dup ' + m[1];
    if ((m = s.match(/^跳过\s+(.+)$/))) return 'Skip ' + m[1];
    if ((m = s.match(/^Live 视频\s+(.+)$/))) return 'Live Video ' + m[1];
    if ((m = s.match(/^与\s+(.+)\s+相同$/))) return 'Identical to ' + m[1];
    if ((m = s.match(/^剩余\s+(.+)$/))) return 'Free ' + m[1];
    if ((m = s.match(/^磁盘剩余\s+(.+)$/))) return 'Disk Free ' + m[1];
    if ((m = s.match(/^保护阈值\s+(.+)$/))) return 'Min Free ' + m[1];
    if ((m = s.match(/^退出\s+(.+)？$/))) return 'Sign out ' + m[1] + '?';
    if ((m = s.match(/^邮件：发送成功(.*)$/))) return 'Email: sent successfully' + m[1];
    if ((m = s.match(/^邮件：发送失败(.*)$/))) return 'Email: failed' + m[1];
    if ((m = s.match(/^连接正常(.*)$/))) return 'Connected' + m[1];
    if ((m = s.match(/^连接失败(.*)$/))) return 'Connection failed' + m[1];
    if ((m = s.match(/^加载失败：(.+)$/))) return 'Load failed: ' + m[1];
    if ((m = s.match(/^不选 = 全天不限；支持跨午夜，按服务器时区\s+(.+)\s+生效$/))) return 'Empty = 24/7; supports overnight windows in server TZ ' + m[1];
    if ((m = s.match(/^留空 = 不限；支持单边范围，按服务器时区\s+(.+)\s+生效$/))) return 'Empty = all dates; supports open-ended range in server TZ ' + m[1];
    if ((m = s.match(/^「(.+)」是云端下载目录，里面的照片来自 Google 相册。勾选上传可能导致重复上传或回环，确定要纳入上传吗？$/))) {
      return '"' + m[1] + '" is your Google Cloud Download directory. Enabling upload here may cause duplicates or loops. Include it anyway?';
    }
    if ((m = s.match(/^勾选「整个图库」会同时包含云端下载目录「(.+)」，可能导致重复上传，确定继续吗？$/))) {
      return 'Selecting Entire Library will also include "' + m[1] + '", which may re-upload downloaded photos. Continue?';
    }
    if ((m = s.match(/^「(.+)」$/))) return '"' + m[1] + '"';
    if ((m = s.match(/^(.+)（(\d[\d,]*)）$/))) return m[1] + ' (' + m[2] + ')';
    return s;
  }

  function tr(str) {
    if (LANG !== 'en' || str == null) return str;
    var s = String(str);
    if (!s.trim()) return str;
    var leadMatch = s.match(/^(\s*·\s*|\s*)/);
    var lead = leadMatch ? leadMatch[0] : '';
    var rest = s.slice(lead.length);
    var trailMatch = rest.match(/(\s*·\s*|\s*)$/);
    var trail = trailMatch ? trailMatch[0] : '';
    var core = rest.slice(0, rest.length - trail.length);
    if (!core) return str;
    if (Object.prototype.hasOwnProperty.call(EXACT, core)) return lead + EXACT[core] + trail;
    if (core.indexOf(' · ') !== -1) {
      var parts = core.split(' · ');
      var mapped = [];
      for (var i = 0; i < parts.length; i++) mapped.push(trSingle(parts[i].trim()));
      return lead + mapped.join(' · ') + trail;
    }
    if (core.indexOf('；') !== -1 && core.indexOf('群晖顶层目录') !== -1) {
      return core; // keep path list warnings readable
    }
    return lead + trSingle(core) + trail;
  }

  function applyAttr(el, attr, origKey) {
    var cur = el.getAttribute(attr);
    if (cur == null) return;
    if (el[origKey] === undefined) el[origKey] = cur;
    var next = (LANG === 'en') ? tr(el[origKey]) : el[origKey];
    if (cur !== next) el.setAttribute(attr, next);
  }

  function shouldSkipEl(el) {
    if (!el || el.nodeType !== 1) return true;
    var tag = el.tagName;
    if (tag === 'SCRIPT' || tag === 'STYLE' || tag === 'CODE' || tag === 'PRE') return true;
    if (el.closest && el.closest('.fname, .data, .log .msg, code, pre, [data-no-i18n]')) return true;
    return false;
  }

  function applyI18n(root) {
    if (!root) return;
    document.documentElement.lang = (LANG === 'en') ? 'en' : 'zh-CN';
    if (root.nodeType === 1) {
      applyAttr(root, 'placeholder', '_gmOrigPh');
      applyAttr(root, 'title', '_gmOrigTitle');
      applyAttr(root, 'aria-label', '_gmOrigAria');
      applyAttr(root, 'data-label', '_gmOrigLabel');
    }
    var walk = document.createTreeWalker(root, NodeFilter.SHOW_ELEMENT | NodeFilter.SHOW_TEXT, null);
    var node;
    while ((node = walk.nextNode())) {
      if (node.nodeType === 1) {
        if (shouldSkipEl(node)) continue;
        applyAttr(node, 'placeholder', '_gmOrigPh');
        applyAttr(node, 'title', '_gmOrigTitle');
        applyAttr(node, 'aria-label', '_gmOrigAria');
        applyAttr(node, 'data-label', '_gmOrigLabel');
      } else if (node.nodeType === 3) {
        var p = node.parentElement;
        if (!p || shouldSkipEl(p)) continue;
        if (node._gmOrig === undefined) node._gmOrig = node.nodeValue;
        var val = (LANG === 'en') ? tr(node._gmOrig) : node._gmOrig;
        if (node.nodeValue !== val) node.nodeValue = val;
      }
    }
  }

  function setLang(next) {
    LANG = (next === 'en') ? 'en' : 'zh';
    try { localStorage.setItem(STORAGE_KEY, LANG); } catch (_) {}
    document.documentElement.lang = (LANG === 'en') ? 'en' : 'zh-CN';
    return LANG;
  }

  window.GM_I18N = {
    getLang: function () { return LANG; },
    setLang: setLang,
    isEn: function () { return LANG === 'en'; },
    locale: function () { return LANG === 'en' ? 'en-US' : 'zh-CN'; },
    formatDurSec: formatDurSec,
    tr: tr,
    applyI18n: applyI18n
  };
})();
