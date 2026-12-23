# 纪检工作台 / PoliceStyleWorkspace 技术文档

# **纪检工作台 / PoliceStyleWorkspace**

纪检工作台是一个面向警务化管理日常工作和扣分记录维护的本地化桌面 Web 应用。项目由 Go 单体服务、内嵌 Vue 前端和 EUI\-NEO Windows GUI 管理端组成，运行数据默认保存在发布目录内。

## **功能**

### 申诉模板导出

常规扣分记录、寝室整体差记录均可打开申诉窗口：填写大队/区队与复议说明、上传或删除照片后，调用 Word 插入图片生成 `.doc` 申诉文档，并连同证据照片打包成 zip；单条导出与批量汇总均支持。

两套模板与上传入口的对应关系：

| 记录类型 | 记录 ID | 模板 | 上传入口 | 插入位置 |
|---|---|---|---|---|
| 大队督察 | 普通 ID | `handlers/embedded/squad_appeal_template.doc` | 大督扣分照片 | `<photo>` |
| | | | 申诉照片 | `<photo_appeal>` |
| 校督 | `xd_` 前缀 | `handlers/embedded/school_appeal_template.doc` | 扣分项目截图 | `<photo1>` |
| | | | 扣分照片 | `<photo1>` |
| | | | 证据照片 | `<photo2>` |

- 前端上传组件按类型区分（`uploadAppealPhoto('screen' | 'dd' | 'appeal')`），三类文件分别存进 `screen_photos` / `dd_photos` / `appeal_photos`。校督的「扣分项目截图」与「扣分照片」导出时**都插到同一个 `<photo1>`**（先截图后照片），所以两个按钮指向文档里同一个位置。校督旧数据一直存在 `appeal_photos`，因此历史照片会自动落到 `<photo2>`（证据照片）位置，无需迁移 JSON。
- **校督导出校验**：`扣分项目截图` 与 `扣分照片` 缺任意一类就直接拒绝导出（HTTP 400，前端导出按钮同时置灰并提示缺哪一类）。批量导出不整批中止——失败的那几条跳过，成功的照常打包，并在压缩包里生成 `导出失败记录.txt`（记录 ID + 原因），响应头 `X-Appeal-Skipped` 给出失败条数，前端据此弹黄色提示。
- **图片格式按内容判定**：`detectAppealImageExt` 只看文件头（JPEG `FF D8` / PNG `89 50 4E 47` / WEBP `RIFF…WEBP`），落盘时用判出来的扩展名，不再拿上传文件名的扩展名去比对。聊天工具（企业微信/QQ）导出的图片经常被命名成 `.png` 实际是 JPEG，旧逻辑会误报「扩展名不匹配」。
- **校督导出文件名**按校监下发表单的列序拼：`学号 姓名 寝室号 违纪事项 日期.doc`（单条导出的 `.doc`、批量导出的文件夹名与 `.zip` 名同一套规则），段间单个空格、取不到的段直接省略，不会留下连续空格。例：`2026001 张三 10001 物品摆放不规范（其他）衣服在床上 09.29.doc`。
  - 学号/姓名取**认定学生**（多人逗号连接）；未认定时姓名段写 `未认定`。
  - 寝室号取**记录自身「姓名」列**的原文 —— 校督扣分表在那里写寝室号，而不是写学生姓名。扣分表表示寝室有 `xx#xxx` 与 `xxxxx` 两种写法，`appealDormNumber` 会先按原值、再去掉 `#`（含全角 `＃`）与 `-` 后，拿两种写法分别到 `dorm` 表里查，**查到才作数**；查不到（写成学生姓名、区队名，或该寝室还没在「寝室管理」里登记，如 `10#501`）就省略这一段。
  - 认定学生的姓名/区队名自然查不到，因此不会误当寝室号（`2026002 李四 违反食堂相关管理规定 09.29.doc`）。
- 大队督察（`squad_appeal_template.doc`）的文件名规则未变（`月.日` + `扣分项目`，加姓名/学号分组文件夹）。
- 文字占位符（`<grade>` / `<class>` / `<student_ids_name>` / `<student_id>` / `<date>` / `<record_date>` / `<record_content>` / `<text_content>`）用 Word Range 赋值替换（`$range.Text = ...`），只换文字、保留原占位符所在处的字体与段落格式；`<student_id>` 填认定学生学号，多人用逗号连接，未认定时留空。
- 照片插入前按“表格宽度的 90%”封顶：自然宽度超过 90% 就等比缩小到 90% 以内（Word 会把 Width 吸附到 0.5pt，故再减 0.5pt），比上限窄的照片保持原尺寸、不放大。宽度取自插入点所在单元格（两个模板的照片行都是整行合并单元格，单元格宽度即表格宽度）。
- **校督模板整表压在一页内**：插入照片后若文档超过一页，就对本次插入的所有图片做等比二分搜索（12 次迭代，每次 `Repaginate` 后用 `ComputeStatistics(2)` 实测页数），取“仍能一页”的最大缩放比例，所以照片会尽可能大而不是一刀切缩小。只对校督模板启用（`wordAppealConfig.FitOnePage`），大队督察模板保持原行为。
- `render.ps1` 以无 BOM 写出、由 Windows PowerShell 按 ANSI 读取，所以脚本内容必须保持纯 ASCII（注释也只用英文）。
- 已上传的照片以**缩略图 + 文件名**的形式平铺在弹窗里（`ElImage`，可点击放大、左右切换预览），不再是只列文件名。图片来源是 `GET /api/appeal/photo?key=<记录ID>&filename=<生成名>`：文件名复用删除那套严格校验（小写化、白名单扩展名 `.jpg/.jpeg/.png/.webp`、必须匹配服务端生成格式 `<16位小写hex>_<6位小写hex><ext>`），再用 `safeExistingAppealPhotoPath` 做软链接与目录越界检查，最后才交给 `http.ServeFile`，因此路径穿越、伪造文件名、越界符号链接都会被拒（返回 400/404）。
- 照片仍存放在 `config/evidence_<记录ID>/` 下；导出 zip 时两类照片都会放进 `证据/` 目录（`appealEvidenceFiles` 去重）。

### 扣分记录管理

学生信息、学期、寝室、常规扣分记录、寝室整体差记录管理，具备增删改查基本功能。

常规扣分记录管理与寝室整体差扣分记录管理右上角均有「添加项目」按钮，用手工录入一条记录，不必走 Excel：

- 常规扣分「添加项目」：姓名、日期（日历 + 时刻表，默认打开时取当前日期与时刻）、认定（在学生列表中多选，可搜学号/姓名）、扣分内容、分数、是否计入区队周扣分、扣分类型（大队督察扣分／校督扣分）。`姓名` 留空时按「认定」的学生姓名自动拼接；姓名与认定至少要有一个。扣分类型选校督时记录 ID 加 `xd_` 前缀，申诉导出即走校督模板。提交到 `POST /api/deductions`，入库与认定关联在同一事务内完成（`models.CreateDeductionRecordWithOwnership`）。
- 寝室整体差「添加项目」：日期、寝室名称、扣分项目、分数。日期按天存为 `YYYY-MM-DD 00:00:00`，与 Excel 导入保持一致；分数不可为负。提交到 `POST /api/multi-deductions`（`models.CreateMultiDeductionRecord`）。

### 《警务化管理日常检查表》(.xls) 导入

常规扣分记录的「导入 Excel」还兼容学校下发的 **《警务化管理日常检查表》**（老式 `.xls`，见 `handlers/inspection.go:parseInspectionRows`）。注意这是真正 BIFF8 的 `.xls`（OLE2 复合文档），**excelize 读不了**，所以：

- 上传接口按**文件头**判断（`D0 CF 11 E0` = OLE2），`.xls` 走 `github.com/shakinm/xlsReader` 读成 `[][]string`，`.xlsx` 仍走 excelize；两者随后共用 `importDeductionRows` 这一套版式识别。前端 `accept` 也放开了 `.xls`。
- 版式：第 1 行是标题 + 「检查日期：x年x月x日」，第 2 行表头为 `区队 | 内务组 | 扣分分值 | 警容风纪组 | 扣分分值 | 生活秩序 | 扣分分值 | 总扣分`，之后**每个区队占一段**（区队名只在该段首行，向下沿用）。
- 只取 `区队` 列等于当前配置区队（工作台「区队」）那一段，并按 `内务组` / `警容风纪组` / `生活秩序` 三列取出内容；各自右侧的「扣分分值」列作为分数，非数字（如「提醒」）记 0 分。
- 导入日期取标题里的「检查日期」并补成 `YYYY-MM-DD`，**时分秒取导入时的当前时刻**。
- 每行内容按 `splitInspectionItem` 拆成「姓名 + 扣分项目」，规则（时间关键词：`上午 早一集合 早二集合 中午带开 早二 早操 早一 下午 中午 傍晚 晚上 晚点名前 晚点名`，取行内最靠前、同位取最长，所以 `早一集合` 不会被 `早一` 抢先）：

  | 原内容 | 姓名 | 扣分项目 |
  |---|---|---|
  | `张三 上午 腰带摆放不规范` | 张三 | `上午 腰带摆放不规范` |
  | `李四早二阳台晾衣杆摆放有问题` | 李四 | `早二阳台晾衣杆摆放有问题` |
  | `王五 早一离寝未断电` | 王五 | `早一离寝未断电` |
  | `早二 张三 腰带挂置不规范`（时间写在最前） | 张三 | `早二 腰带挂置不规范` |
  | `早二 张三被子差`（时间在前 + 姓名连写） | 张三 | `早二 被子差` |
  | `张三 早一集合 离寝未断电` | 张三 | `早一集合 离寝未断电` |
  | `早二包干区脏` | 区队名称 | `早二包干区脏` |
  | `早二 10001消防箱上有杂物` | 区队名称 | `早二 10001消防箱上有杂物` |
  | `赵六 滑柜未完全贴进`（无时间关键词） | 赵六 | `滑柜未完全贴进` |
  | `10002 早二 厕所灯未关` | 10002 | `早二 厕所灯未关` |
  | `10003孙七上午地面脏` | 孙七 | `上午地面脏` |

  「时间写在最前」由 `splitTimeFirstItem` 处理：关键词后面**能在 `students` 表里认出姓名**（且姓名后还有扣分项目）时，把姓名拆出来、时间关键词挪到扣分项目开头，于是 `早二 张三 腰带挂置不规范` 与 `张三 早二 腰带挂置不规范` 得到完全相同的记录；认不出就维持「整行记到区队名下」，这样 `早二 包干区窗槽脏` / `早二 包干区 有垃圾` 才不会被误拆成姓名=`包干区`。

  （上表姓名与编号均为占位示例；真实姓名只在导入时从本地 `students` 表匹配，不写入文档或日志。）

- 姓名只按原样记入 `student_name`，能不能认到学生由 `persistDeductionRows` 按姓名匹配 `students` 决定：**匹配不到就是「未认定」**（如上面的 `区队名称`、`10002`），可在扣分记录管理或本周扣分条目汇总里用「编辑认定」补上。
- 同一张表里"姓名+内容+分数"完全相同的条目只导一次，避免同一秒内生成同一个记录 ID 而互相顶掉；导入类型恒为**大队督察**（不加 `xd_` 前缀）。
- 依赖 `github.com/shakinm/xlsReader`（纯 Go），已随项目缓存；本机 `go build` 离线可用，换机器构建需要能访问 Go 模块代理。

### 区队名称与每日通报表导入

工作台第一个卡片为「区队」，显示当前区队名称（**默认空**，需自行设置），点击后在弹窗中修改；名称存放在单列表 `squad(squad_name)` 中，由 `models.CreateSquadTable` 在初始化时建表（`defaultSquadName` 为空时不预置任何行），接口为 `GET /api/squad` 与 `PUT /api/squad`。未设置时，每日通报表导入与日常检查表导入会提示「未配置区队名称」并拒绝导入。

常规扣分记录的「导入 Excel」除导入模板外，还兼容信网学院每日下发的《警务化管理扣分表》（`.data/` 下样例），识别逻辑见 `handlers/deduction.go:parseMassNoticeRows`：

- 表首标题形如「信网学院日警务化管理通报结果（9月7日）」，取其中 `a月b日` 与当前年份拼成 `YYYY-MM-DD`。
- 表头为 `序号 | 区队 | 姓名 | 时间 | 轻微违纪违规行为 | 建议扣分 | 总扣分`；`姓名`→记录姓名（按姓名智能匹配认定学生），`轻微违纪违规行为`→扣分项目，`建议扣分`→分数。
- 只导入 `区队` 与已配置区队名称一致的行（区队名只在每个区队块的首行出现，会向后沿用）；表格中没有该区队时给出提示。
- `时间` 列（上午/下午）与程序按当前时刻判定的时间段比较：一致时 `hh:mm:ss` 取当前时刻，不一致时上午记 `08:00:00`、下午记 `18:00:00`。
- 记录按常规（大队督察）规则生成 ID，不做校督转换（校督扣分请用导入模板，类型逐行判定，见「常规扣分导入的校督／大队督察判定」）。
- 同一张表里「姓名+项目+分数」完全相同的条目只导一次（合并单元格版式下所有行的时分秒都是导入时刻，重复条目会生成同一个记录 ID）。

这种表有两种版式，`parseMassNoticeRows` 都能识别：

1. **三列分开**：`姓名` / `时间` / `轻微违纪违规行为` 各自成列（原版式）。
2. **三列合并**：这三列被并成一格（`w:mergeCell` 形如 `C3:E3`），整条 `姓名 时间 扣分项目` 全部写在「姓名」列，另两列全空。这类行交给《日常检查表》那套 `splitInspectionItem` 拆分；因为时间列本就是空的，`hh:mm:ss` 一律取**导入时的当前时刻**。

合并版式里「姓名」列实际出现的写法与拆分结果（`区队` 指当前配置的区队名）：

| 「姓名」列原文 | 姓名 | 扣分项目 | 说明 |
|---|---|---|---|
| `张三 中午 枕头摆放不规范` | `张三` | `中午 枕头摆放不规范` | 姓名在 `students` 表里能匹配到 → 直接认定 |
| `李四早二被子差` | `李四` | `早二被子差` | 姓名与时间连写、无空格；认不出学生则按未认定入库 |
| `王五 上午 被子差` | `王五` | `上午 被子差` | 时间关键词留在扣分项目里 |
| **`早二 赵六 腰带挂置不规范`** | `赵六` | `早二 腰带挂置不规范` | **时间写在最前**，见下方说明 |
| **`早二 孙七枕头套放反了`** | `孙七` | `早二 枕头套放反了` | 时间在前 + 姓名与项目连写，靠姓名前缀匹配拆开 |
| **`早二 周八 枕头套放反了`** | 区队名 | 整行 | 姓名不在 `students` 表里 → 维持「整行记区队」 |
| **`吴九 早一集合 离寝未断电`** | `吴九` | `早一集合 离寝未断电` | 新时间关键词 `早一集合` / `早二集合` / `中午带开` |
| `早二包干区有垃圾` / `早二 包干区窗槽脏` | 区队名 | 整行 | 没有归属人（包干区等） |
| `10002 早二 离寝未断电` | `10002` | `早二 离寝未断电` | 数字按寝室号原样记在姓名列，同现有的 `10003` 记录 |
| `10004窗帘未拉开` | 区队名 | `10004窗帘未拉开` | 无空格也无时间关键词，整行当扣分项目 |
| `郑十 早二 椅子未贴边`（建议扣分 `提醒`） | `郑十` | `早二 椅子未贴边` | 非数字分值记 **0 分**，记录照常导入 |

「时间写在最前」由 `splitTimeFirstItem`（`handlers/inspection.go`）处理：时间关键词后面**能在 `students` 表里认出姓名**、且姓名后面还有扣分项目时，把姓名拆出来、时间关键词挪到扣分项目开头，因此 `早二 赵六 腰带挂置不规范` 与 `赵六 早二 腰带挂置不规范` 得到完全相同的记录。认不出姓名就维持「整行记到区队名下」，这样 `早二 包干区窗槽脏` / `早二 包干区 有垃圾` 才不会被误拆成姓名=`包干区`。

**整条写进「时间」列**的表格也兼容：某些行的 `C:E` 合并丢失、内容被填到了「时间」列（如 `D1='早二 钱十一 枕套脏'`），此时姓名列为空，`parseMassNoticeRows` 会退到「时间」列取整条（`massNoticeCombinedCell`）。只有当「时间」列里除时间关键词外还有内容时才算整条，所以旧版式里孤立写着的 `上午` / `下午` 不会被当成扣分条目。

「姓名」列只填了姓名、项目列为空的行（普通通报表里的残缺行）会被跳过，不会生成一条内容等于姓名的记录。

### 常规扣分导入的校督／大队督察判定

「导入 Excel」使用 `handlers/embedded/deduction_template.xlsx`，表头为 `日期 | 姓名 | 扣分项目 | 分数 | 违规学号`（`学号` 或 `违规学号` 列必需）。扣分类型**逐行判定**，依据是该行「日期」的写法，见 `handlers/deduction.go:isSchoolSupervisionDate`：

- 该行日期写成「月.日」（如 `9.7`、`10.12`，正则 `^\d{1,2}\.\d{1,2}$`）→ **校督扣分**：`schoolSupervisionDate` 补当前年份成 `YYYY-MM-DD 00:00:00`，负分取绝对值，记录 ID 加 `xd_` 前缀。
- 其余写法（完整时间戳 `YYYY-MM-DD HH:MM:SS` 等）→ **大队督察扣分**：日期原样入库，分数保留符号，ID 为纯 md5。

补充规则：

- 同一张表允许校督行与大队督察行**混排**，互不影响。
- 日期为空的行沿用**上一行**的判定类型，再按该类型补当前时间（兼容表内合并单元格）；日期列整体缺失时全部按大队督察处理。
- 前端申诉窗口按记录 ID 前缀判断类型：`row.id.startsWith('xd_')` → 校督申诉模板（导出分类 `校督`），否则大队督察申诉模板（导出分类 `大队督察`）。因此记录 ID 前缀与逐行判定必须成对使用。
- 每日「警务化管理通报结果」表格走 `parseMassNoticeRows` 分支，永远按常规（大队督察）入库，不做校督转换。

### 每周扣分展示与导出

日常综合管理按周次展示每日分数，支持导出。

「本周扣分条目汇总」按常规扣分/寝室整体差分区列出该周全部记录：常规扣分可直接编辑、删除，寝室整体差可编辑、删除并进入子项管理；改动后自动刷新周详情与条目列表。

- 两个分区都必须用 `LEFT JOIN` 查（`handlers/workspace.go:DailyManagementWeekRecords`）：未认定的常规扣分记录**没有** `ownership_single_subrecords` 行，用 `INNER JOIN` 会把整条记录丢掉；同理没有指定负责学生的整体差子项也会被丢掉。`GROUP_CONCAT` 在无匹配行时返回 `NULL`，要 `COALESCE(..., '')` 才能扫进 `string`。
- 常规扣分「认定学生」列与整体差子项「负责学生」列为空时显示「未认定」；整体差记录没有子项时展开区提示「该记录没有子项（无子项）」。
- 两个表格最左列是「申诉模板」标记：**只有该记录的「申诉情况说明」写了内容**才显示绿色 `已保存` 标签，否则不显示。判定在 `DailyManagementWeekRecords` 里通过 `a.appealStore()` 取到记录后用 `appealTemplateSaved`（`found && strings.TrimSpace(text_content) != ""`）完成，结果放进 `template_saved` 字段。因此只传了照片没写说明的不算，批量导出自动建的空条目也不算。
- 常规扣分「认定学生」列带「编辑」按钮，直接调起共用的「编辑认定」弹窗（`PUT /api/deductions/{id}/recognition`），保存后自动刷新本周条目列表；认定清空即回到「未认定」。该弹窗因此从扣分记录管理页移到 `<main>` 下的共享弹窗区（与申诉、编辑扣分记录弹窗并列），否则在日常综合管理页不会渲染。`startEditRecognition` 同时兼容两种行形状：扣分记录管理页给 `recognized_student_ids`、本周条目汇总给 `student_ids`。

学期总表动态统计，支持导出。

### 月表导出（学生纪律作风记实考评扣分汇总表）

侧栏「月表导出」是**独立页面**（路由 `/monthly-export`，页面文件 `web/monthly-export.html`，与其它页面一样进 `web/vite.config.ts` 的 `rollupOptions.input`，并由 `main.go` 注册 `GET /monthly-export`），不在日常综合管理页里。选定日期范围后调用 `GET /api/monthly-summary/export?start=YYYY-MM-DD&end=YYYY-MM-DD`（`handlers/monthly_summary.go`）。

- 版式直接编译进二进制（`handlers/embedded/monthly_summary_template.xlsx`）。标题里**只替换 `<class>`** 为 `squad` 表的区队名，月份保留模板里写死的 `第x月`（需要时导出后手改，不做任何推算）。
- 表格结构：第 2 行 `姓名 | 学号 | 扣分情况(C:F 合并)`，第 3 行 `日期 | 项目/情形 | 合计 | 签名`，第 4 行起每个学生一段，**姓名/学号/合计/签名四列纵向合并**，段内一行一条扣分，`合计` 是该生本区间内的分摊分值之和。
- 统计口径与周统计一致：**只取已认定学生的记录，分值为 0 的条目不计入**（未认定的记录天然进不来，因为走的是 `ownership_*` 内连接）；分摊公式仍是常规扣分 `记录分 ÷ 认定人数`、寝室整体差 `记录分 ÷ 子项数 ÷ 负责人数`。
- **来源记录 ID 以 `xd_` 开头（校督扣分）的条目，「项目/情形」单元格字体标红**，方便一眼区分校督与大队督察。
- 学生按学号升序排列，段内按日期、项目排序；`end` 含当天（上界取次日零点）。

写 xlsx 时踩过的两个 excelize 坑，改样式代码时要留意：

- 模板由 Excel 存出，空填充写成 `patternType="none"`，被 excelize 解成 `Fill.Pattern = -1`，而 `NewStyle` 只接受 0..18，直接回写会报 `fill pattern value must be between 0 and 18`，**这个错误被 `NewStyle` 返回、样式悄悄退回原值**（表现为标红不生效）。`monthlyCellStyle` 因此把越界的 Pattern 归零。
- excelize 读 `rgb="FF000000"` 时只留 `000000`，但**写回时会自己再补一次 alpha**；若这里传 8 位（`FF000000`）就会写出 `rgb="FFFF000000"` 这种 10 位非法值，Excel 与 openpyxl 都打不开。`monthlyFontColor` 因此把字体与边框颜色统一压成 6 位 RGB。

### 包干区自动轮值

工作台展示当前学期、轮值包干区寝室

- 当前轮值寝室根据当前日期所在学期周序计算：`weekIndex = floor((now - semesterStart) / 7天)`，`dutySeq = weekIndex % dormCount + 1`，再按寝室 `seq` 匹配。

### 未指定条目提醒

未指定条目、无子项寝室整体差等统计卡片，并可点击查看明细。

- 未指定条目包括未认定学生的常规扣分记录，以及存在未分配负责学生子项的寝室整体差记录。

- 无子项寝室整体差通过 `NOT EXISTS` 检查主记录是否没有任何子项。

### **扣分实时计算**

警务化扣分统计代码集中在 `handlers/workspace.go`。

工作台统计：

- `WorkspaceStats` 统计常规扣分条数、寝室整体差条数、无子项寝室整体差条数、总扣分、未指定条目、学期外记录和当前轮值寝室。

- 总扣分为常规扣分表 `SUM(score)` 加寝室整体差表 `SUM(score)`。

日常综合管理分数计算在 `fillDailyScores`：

- 常规扣分：一条记录如果认定了 N 名学生，每名学生承担 `record.score / N`。分摊前先检查该记录的"是否计入区队周扣分"（`include_weekly`）：为 `0`（不计入）时整条记录跳过，不参与任何周统计。
- 寝室整体差：一条主记录如果有 M 个子项，某子项分配给 N 名学生，则该子项每名学生承担 `record.score / M / N`。寝室整体差恒为计入。

- 周统计按日期聚合到 `student_id + day`；学期汇总再按周累加，最终按总扣分降序展示。

- **周区间由「每周管理设置」决定**（日常综合管理页右上角按钮）：统计周从**每周的某个星期几的某个时刻**开始，配置长期保存在 `weekly_settings` 表，对所有学期生效。默认「每周五 00:00 起算」，与历史口径一致。

  - 第 1 周：学期开始日 `00:00:00` → 第一个边界时刻（可能不足 7 天）；最后一周：末尾边界 → 学期结束日 `23:59:59`。
  - **边界精确到时刻**：区间比较用完整时间戳 `submit_date >= start AND submit_date < end`，所以边界时刻之前/之后的记录落在**不同周次**。例如边界设为「周五 15:07」且学期 09-04（周五）开学时，09-04 15:07 之前的记录算第 1 周（这一周只有 15 小时），15:07 起算第 2 周。
  - 逐日列是该周**覆盖到的每一个日历日**：区间可能从某天的中间开始、到某天的中间结束，这些被部分覆盖的日子同样出一列，记录按发生日期归列，从而保证「逐日合计 = 周合计」。边界为 00:00 时与原来完全等价（每周 7 列）。
  - 涉及位置：日常综合管理的周列表/周详情/周导出/学期汇总、每日播报的周次与包干区轮值、周报、惩戒名单。
- **源记录 UUID（`source_uuid`）**：`police_style_records_single_subrecords` 和 `police_style_records_multi_subrecords` 都有 `source_uuid` 列（可为空，xlsx 导入/手工录入的为空）。新系统导入时写入源记录 UUID，**按 UUID 判重**：同一源记录只入库一次，内容/姓名/分数改了也不会再插一条（常规扣分和寝室整体差两个表互相查）。**申诉已通过**的记录不再跳过，而是照样入库、扣分记 0。
- **均分记录按 splitId 合并入库**：新系统里带 `splitId` 的均分记录，入库时按 `splitId` 合并成一条——归责学生合并（全部认定）、分值合并（申诉通过的按 0 分）、扣分内容取公共原因（如「包干区脏」），`source_uuid` 记 `splitId`。判重 / 回看补报时同样**先看 splitId 再看各子记录 id**（旧日志没有 splitId 时退化为子记录 id 比对）。

- **回看补播（增量补齐）**：新系统每日播报除了抓当天全量，还回看「上一周边界日 ~ 昨天」这一段（`xinwangLookbackDates`，按每周统计边界的星期几算）。回看抓到的记录会与**播报日志数据库**里已播过的记录比对（`xinwangReportedIDs`，从 `daily_report_cache.response_raw` 的 `records`/`supplement` 里取记录 UUID）：没播过的就是增量，追加在每日播报末尾的「**补播：前几日新增记录 N 条**」表格里（表格列与每日记录表一致，日期列显示原日期），并在 `auto_import=1` 时一并入库。回看时的违纪通知单会按跨到的月份抓全。
- **违纪通知单（性质后缀）**：新系统链路在抓完 4 类扣分后，会再调一次 `GET /api/discipline-notices?month=YYYY-MM`（月份取播报日期所在月），按通知单里的 `deductionId` 与扣分记录 ID 对齐；命中的扣分项在**内容结尾**追加性质括号，例如「规定时间外违规使用电子产品留寝室打游戏(大队通报批评)」。没有通知单的扣分项保持原样。

  性质文字按通知单的 `level` / `score` 映射（与页面上那个标签一致）：`major` 或分值 ≥ 0.5 → `大队通报批评`；`minor` 或 0 < 分值 < 0.5 → `轻微违纪通知单`；分值 ≥ 1 → `学生处通报批评`。抓取失败只写进播报日志的 `errors`，不影响播报。
  - **边界日播报时间**（`daily_report_config.boundary_report_time`）：边界日当天的每日播报改在这个时刻发（默认留空表示沿用每日播报时间，当前线上设为 `11:00`），其余日子仍用 `fetch_time_everyday`（21:00）。周报仍是在边界日那次播报之后附带发送。
  - **周报跟着边界日走**：不再固定周五，而是在**边界所在的星期几**、**按每日播报的播报时刻**发送（不是在边界时刻发）。汇总的是「在当天边界时刻结束」的那一周；若边界时刻晚于播报时刻（例如边界周五 23:00、播报 21:00），也照常发送，此时该周最后几个小时的记录尚未产生。

- **每日照片导出**（日常综合管理页右上角，与「每周管理设置」并排）：选一个日期，把当天「常规扣分」+「寝室整体差」（含子项）记录已上传的照片打成一个 zip。接口 `GET /api/daily-management/photos-export?date=YYYY-MM-DD`，响应头 `X-Exported-Photos` 给出张数，当天没有任何照片返回 404。

  压缩包结构：顶层目录是 `yyyy.mm.dd照片`（如 `2026.11.14照片`），每条扣分记录一个「项目」（项目名取扣分项目文本；寝室整体差取 `寝室名 + 内容`）：

  | 该项目照片数 | 结构 |
  |---|---|
  | 1 张 | `2026.11.14照片/项目名称.jpg`（不建子文件夹） |
  | 多张 | `2026.11.14照片/项目名称/1.jpg`、`2.png` … |

  同名项目自动加 `-2`、`-3` 后缀；文件名里的 `/\:*?"<>|` 会替换成 `_`。照片包含「扣分照片」「扣分项目截图」「申诉照片」三类（按文件名去重）。
  - 学期起止日期不再限制星期几（前端日期选择器与后端 `models/semester.go:Validate` 都已放开），只要求结束日晚于起始日。


- 学期汇总（`DailyManagementSummary` / `ExportDailyManagementSummary`）忽略"是否计入区队周扣分"这一选项，统计全部记录；只有周维度（周详情、周导出、周报）才排除不计入的记录。

- 导出明细使用同一分摊逻辑，代码见 `fillDailyExportDetails`。周导出的 sheet2 明细/学期汇总的"扣分记录"表照常列出该周全部记录（含寝室整体差子项），并带一列"是否计入区队周扣分"（是/否，寝室整体差恒为是）。

- **未认定的记录也会列出**（`deductionDetailRows`），三类没有归属的行姓名列统一显示「未认定」（常规扣分记录里本身存了原始姓名时优先显示那个姓名）：
  - 常规扣分没有任何认定学生 → 整条记录的分数记成一行；
  - 寝室整体差子项没有负责学生 → 按 `record.Score / 子项数` 记成一行；
  - 寝室整体差主记录**连子项都没有**（"无子项"）→ 整条记录的分数记成一行。

  所以明细表分数列的合计就等于该周列出的全部扣分项之和，与 `include_weekly`、认定状态无关。

- 周导出的 sheet2 明细在最后额外加一行**总计**：A 列写「总计」（与 sheet1 的总计行同一写法），**D 列（分数）填该周明细各行的分数合计**。这是"明细表自身的合计"，包含 `是否计入区队周扣分 = 否` 的行和未认定的行，因此可能与 sheet1 的总计（只算计入项、只算已认定学生）不同。

- 惩戒名单统计（`computePunishmentEntries`）同样在分摊前排除不计入的常规扣分记录。

### **惩戒名单统计**

按周对每名学生累计"计入惩戒分值"（LogicScore），当周累计达到阈值（默认 `0.3`）即进入惩戒名单，实现位于 `handlers/punishment.go`（`computePunishmentEntries`）。每条记录区分 `RawScore`（计入综测分值 = 应分摊原始分）与 `LogicScore`（计入惩戒分值 = 实际参与惩戒累计的分）。

时间窗口：给定学期与周序号 `weekIndex`，取 `[学期起始 + weekIndex×7 天, 学期起始 + (weekIndex+1)×7 天)`，末端截断到学期结束。周定义为某一周的周五到下一周的周四，因此学期起始日期为周五、结束日期为周四。

分摊与计入：

- 常规扣分记录：记录分 `S` 认定了 `N` 名学生，每名 `x = S/N`。计入 `logicScoreSingle(x, N)`：`N=1` 计 `x`；`N>1` 时若 `x<0.1` 计 `0`，否则计 `x`。
- 寝室整体差记录：主记录分 `S` 有 `M` 个子项、某子项指派 `N` 名负责学生，每名 `x = S/M/N`。计入 `logicScoreMulti(x, N)`：`N>1` 时 `x<0.1` 计 `0`，否则计 `x`；`N=1`（一人独责）时若 `x<0.1` 计 `0.1`（保底），否则计 `x`。

上榜判定：该生当周所有记录的 `LogicScore` 求和 `total ≥ 0.3` 即入惩戒名单。

微调（避免整体差"一人独责保底 0.1"把总分顶过阈值而误上榜）：对学生的"一人独责整体差子项"（`IsMulti && StudentIDs == 1`）把该项 `LogicScore` 放回其 `RawScore`（去掉保底）后重算 `total`——

- 独责项数 `≥3` 或 `0`：不调整；
- `=1`：放回该项 RawScore 后重算；
- `=2`：先放回 RawScore 较小的一项；若重算后 `total < 0.3`（默认阈值）则该生移出名单，否则再放回另一项。

重算后 `total` 仍 `≥ 阈值`者保留，否则移出。最终按 `total` 降序返回。每日播报周汇总复用同一套逻辑生成"预计惩戒名单"，并逐条列出记录的"计入综测/计入惩戒分值"与"是否惩戒"。

### **每日播报**

警务化管理每日播报支持 VPN 和内网系统抓取、钉钉 Webhook 机器人发送、手动补播、日志保存、日志导出和删除。

寝室信息支持可选手机号，用于每日播报中钉钉机器人真实 `atMobiles` @ 寝室长。

每日播报主流程在 `handlers/daily_report_scheduler.go`：

- `StartDailyReportScheduler` 每秒检查配置时间；到达时间后使用 `daily_report_auto_run.run_key` 保证同一天同一时间只自动执行一次。

- `runDailyReport` 读取播报配置和启用的钉钉机器人，调用 `fetchDailyReport` 抓取内容，再逐个机器人发送并写入 `daily_report_log`。

- `fetchDailyReport` 依次完成 VPN 登录、内网系统登录、按日期抓取扣分记录和未指定条目，最后调用 `formatDailyReportMessage` 生成播报文本。

- `formatDailyReportMessage` 会过滤已申诉记录、去重记录 ID、补充学期周次和本周包干区寝室。

- 当播报日期位于学期内，且为周五、周六、周日或周一，并且轮值寝室配置了手机号时，正文末尾追加包干区任务提醒，同时返回 `atMobiles`。

- `postDingTalk` 使用钉钉 `markdown` 消息格式发送；有手机号时 payload 包含 `at: { atMobiles, isAtAll:false }`，不是只在文本里拼接 `@`。

- **数据来源系统分流**：`daily_report_config.system_type` 决定抓哪个系统（`models.DailyReportSystemSutu` / `DailyReportSystemXinwang`）：
  `0` = 素拓系统（旧的警务化管理页面，走原来的抓取流程，默认值）；`1` = 信网学院督察分队警务化管理系统。
  两个系统共用同一条 VPN 通道，所以分流点在 **`vpnLoginSession` 成功之后**：`1` 走 `fetchXinwangDailyReport`（`handlers/xinwang.go`：先 `GET /api/health` 建立 aTrust 网关会话，再 `POST /api/auth/login` 拿 Bearer token，用本地「区队名称」去 `/api/squads` 换 `squadId`，然后抓 `dormitory`/`roll_call`/`life_order`/`school_supervisor` 四类扣分并**直接落库**），其余走原有的内网登录 → 抓取 → 格式化流程。老库首次启动会自动补 `system_type` 列（默认 0），行为与升级前一致。

- **内网不可用时的降级播报**：`fetchDailyReport` 失败后，若属于 VPN/内网网络故障（`VPN登录失败`、`内网登录失败`、`内网地址错误`、`扣分抓取失败`、`未指定条目抓取失败`，见 `dailyReportNetworkFailure`），仍用本地就能拿到的日期/周次/包干区寝室拼一条降级播报发出，记录区换成一行 `ERROR:网络错误`，包干区 @ 提醒照旧。日志状态记成 `VPN登录失败（已降级发送）` 这类，方便区分「内网挂了」和「钉钉没发出去」；`播报格式化失败` 这类代码/配置问题不降级。

- 抓取原始响应通过 `daily_report_cache` 去重保存，日志通过 `raw_id` 引用；删除日志或机器人时会检查缓存是否仍被其他日志引用。

- 若播报配置开启自动入库（`daily_report_config.auto_import`），日志入库后会把当批抓取记录自动导入常规扣分表：复用"导出制表→导入解析"逻辑；申诉成功(`state=4`)与已删除(`state=7`)的记录被过滤，`violation_ids` 为空的整区/包干区记录按未指定条目导入。

- 播报日志导出 XLSX 的"违规学号"列会按"姓名→学号"自动填充（仅留能匹配到本地学生的），文件可直接回导。

### **定时通知管理**

定时通知用于按计划时间把一条自定义钉钉消息（如包干区打扫提醒）发送到指定机器人，页面入口为 `/report-events`，代码见 `models/report_event.go`、`handlers/report_event.go` 与 `handlers/report_event_scheduler.go`。界面文案统一使用「定时通知」，仅数据库表名与接口路径保留 `report_event` 前缀。

- 表格字段为通知 ID、计划播报时间、播报状态、预计发布内容、发送的机器人、日志、操作；右上角「新增定时通知」以与编辑相同的表单插入。

- 计划播报时间由日历表（`ElDatePicker`）与时刻表（`ElTimePicker`）拼成 `YYYY-MM-DD HH:MM:SS` 落库。

- `status` 为 `0` 表示还未播报、`1` 表示播报成功、`2` 表示播报失败，前端按状态显示标签，并据此把操作列的按钮在「测试」与「重试」之间切换。

- 操作列提供「编辑」（改时间、改内容、改机器人，保存后重置为未播报并清空日志）、「测试／重试」（立即发送并写入日志，失败时按钮显示「重试」）与「删除」。

- `StartReportEventScheduler` 每 15 秒扫描一次到期且未播报的通知并发送；发送串行执行，发送后立即写状态，因此重启不会重复发送。**服务停机期间错过的通知不做自动补播**：超过 10 分钟宽限窗后直接标记为「播报失败」并在日志写入原因，由人工点「重试」补发。

- 发送对象取自 `report_event_to_robots`，**忽略机器人自身的「启用/禁用」开关**——该开关只约束周报，因此被禁用的机器人同样会收到定时通知。

- 正文换行：内容按普通换行（`\n`）入库，前端表格用 `white-space: pre-wrap` 原样展示为相邻两行；发送时由 `handlers/report_event.go:markdownLineBreaks` 把每一行展开为独立段落（空行分隔）。钉钉 markdown 会丢掉单个 `\n`，只有空行才是真换行（[钉钉开发者社区](https://developer.aliyun.com/ask/515046)）。

- `@` 功能：编辑播报内容时输入 `@` 会弹出同学姓名下拉（`ElMention`，选项为「姓名（手机号）」），选中后插入 `@手机号`，支持 @ 多人。发送时 `handlers/report_event.go:reportEventAtMobiles` 从正文里提取 `@手机号`，并把 `@姓名` 也按 `students.phone_number` 解析成手机号，最终以钉钉 `markdown` 消息的 `at.atMobiles` 字段真实 @ 到人（正文必须保留 `@手机号`，钉钉才会渲染成 @）。

### **警务化管理周报**

每周五，每日播报在跑完当日流程后，会额外向所有启用的钉钉机器人发送一份上一周（周五至周四）扣分周报，生成逻辑在 `handlers/daily_report_scheduler.go:formatWeeklySummaryMarkdown`。

周报只读本地库，与当天抓取是否成功无关：代码里它排在 `failures` 判断之前，所以即使内网/VPN 挂了、每日播报降级、甚至钉钉发送失败，周报都照常尝试发送。

- 触发与周窗口：仅当运行日为周五才生成（非周五直接返回，不发周报）；周定义为某一周的周五至下一周的周四，周五发送时由 `dailyReportPreviousWeekInfo` 取刚结束的上一周 `[周起始, 周结束)`，用 `fillDailyScores` 逐日计算每位学生每天的分摊分。

- 本周惩戒名单：复用"惩戒名单统计"（`computePunishmentEntries(weekStart, weekEnd, 0.3)`）得出名单，姓名先于正文列出；正文汇总表中名单成员整行以紫色粗体高亮。

- 汇总表：`姓名 | 学号 | 本周各日分值 | 合计`，仅保留本周总分非 0 的学生，按每人合计降序；表末 `合计` 行给出每日合计与周合计。

- 分值格式化（`formatDeductionScore`）：每个单元格中的非 0 分值，若为有限小数则保留全部位数（如 `0.0125`、`0.075`），若为无限循环小数则保留 3 位小数（如 `0.333`、`0.017`）。

- 惩戒明细：对名单成员逐条展开其记录，标注"计入惩戒分值"与"是否惩戒"，并列出每条记录的"计入综测分值/计入惩戒分值"。

## **登录与鉴权**

会话管理基于session。

**未登录时的静态资源隔离**：登录页是单独内嵌的一页（`loginpage/login.html`，`//go:embed` 进二进制，纯 HTML + 内联 CSS/JS，不引用任何 `assets/*`），由 `/login` 与 `/` 提供，且带 `Cache-Control: no-store`；除 `/login`、`/`、`/favicon.ico`、`/icon.png` 外，**所有业务页面与 `/assets/*`（含前端 bundle）都要求已登录**，未登录一律 302 到 `/login`。这样未登录状态下拿不到 `main-*.js`，也就看不到里面的接口路径与业务规则。已登录访问 `/` 或 `/login` 会 302 到 `/workspace`。实现见 `main.go` 的 `isLoggedIn` / `requireLogin` / `spaHandler`。

登录入口为 `POST /api/login`，实现位于 `handlers/app.go:Login`：

- 请求体包含 `username`、`password`、`timestamp`，前端同时通过 `X-Login-Timestamp` 请求头传递时间戳作为兼容补充。

- 服务端校验用户名非空、时间戳非空且在允许时钟偏差内。

- `loginGuard` 记录同一来源、用户名、时间戳组合，已使用时间戳再次提交会被视为重放。

- 密码校验调用 `models.ValidateLogin`，仅允许 `admin` 用户，密码比较使用 `HashPassword(password, salt)`。

- 登录成功后创建 session 和 CSRF token，设置 `PSW_SESSION_ID` HttpOnly Cookie，并返回 `csrf_token`。

API 鉴权：

- 除 `/api/login` 外，业务 API 在 `main.go` 中统一包裹 `middleware.RequireAuth`。

- `RequireAuth` 先检查 `PSW_SESSION_ID` 是否存在、是否未过期、是否能在内存会话表中找到。

- 对 `POST`、`PUT`、`DELETE` 等非安全方法，额外校验请求头 `X-CSRF-Token` 必须等于当前 session 绑定的 CSRF token。

- 前端 `web/src/api.ts` 会从 `PSW_CSRF_TOKEN` Cookie 中读取 token，并自动为非 GET 请求设置 `X-CSRF-Token`。

- 未认证请求返回 `401`，CSRF 校验失败返回 `403`。

### 会话空闲超时

会话寿命是**空闲 10 分钟**（`main.go:sessionIdleTimeout`），不是登录后固定 10 分钟——只有用户真的在操作，截止时间才往后推：

- 服务端滑动续期：`middleware.RequireAuth` 在校验通过后把 `ExpiresAt` 重置为「现在 + 10 分钟」，并同步重发 Cookie（`Set-Cookie`），否则浏览器会先丢掉 Cookie 而服务端会话还活着。会话表里的过期项由 `cleanLoop` 每分钟清理。

- 后台轮询不算活跃：`GET /api/clock`（前端每 60 秒对时）走的是 `middleware.RequireAuthPassive`，只校验不续期，所以「页面开着但没人动」照样会到点掉线。

- 前端心跳：`App.vue` 监听 `mousedown`/`mousemove`/`keydown`/`wheel`/`touchstart`（5 秒节流），确有操作时最多每分钟调用一次 `POST /api/session/touch` 续期——避免「一直在页面上操作却没有发请求」被误判为空闲。

- 前端兜底：本地同时跑一个 10 分钟空闲计时器（初值取自 `/api/check-auth` 的 `idle_timeout_seconds`），到点直接提示并跳回登录页，不必等下一个请求返回 401。

- `GET /api/check-auth` 会返回 `idle_timeout_seconds` 与 `idle_remaining_seconds`，前端据此对齐自己的计时器。

## **安全性**

- 服务端默认只监听 `127.0.0.1:<port>`，避免对外网卡暴露。

- 登录接口要求请求携带时间戳，服务端基于时间窗口和已使用时间戳阻止重放。

- 登录失败计数采用固定 3 秒窗口：从第一次输错开始累计，3 秒到期清零；窗口内达到阈值后锁定 10 秒，并返回 `请求过于频繁`。

- 登录成功后发放 HttpOnly 会话 Cookie 和 CSRF Token；非 GET 认证接口要求携带 CSRF Token。

- 服务端使用系统互斥锁确保只有一个实例运行。

- 防止并发攻击和重放攻击：登录失败计数使用固定 3 秒窗口，窗口内达到阈值时锁定 10 秒并返回 `请求过于频繁`。

- 钉钉机器人接口POST采用5秒冷却机制，避免并发攻击导致信息轰炸。

敏感信息处理：

- VPN 密码、内网密码、钉钉 Webhook URL、钉钉加签密钥在数据库中保存真实值。

- 接口返回配置和机器人列表时只返回脱敏值；用户提交保存时仍写入真实值。相关处理在 `handlers/daily_report.go` 和 `models/daily_report.go`。

## **数据库**

数据库使用 SQLite，初始化入口在 `models/user.go:Init`。运行参数为 `foreign_keys=ON`、`busy_timeout=5000`、`journal_mode=WAL`、`synchronous=NORMAL`。数据库文件默认位于发布目录同级的 `databases/police_style.db`。

主要表结构：

|表|主键|字段|说明|
|---|---|---|---|
|`user`|`username`|`username`, `password`, `salt`|管理员账号。密码为双 SHA\-256 加盐摘要，见 `models/user.go:HashPassword`。|
|`semester`|`semester_name`|`semester_name`, `start_time`, `end_time`|学期范围。日期字段使用 `YYYY-MM-DD` 文本；起止日期不限制星期几。|
|`weekly_settings`|`id`（恒为 1）|`id`, `weekday`, `clock_time`, `updated_at`|每周统计边界，全局单行长期保存。`weekday` 与 Go 的 `time.Weekday` 一致（0=周日…6=周六），`clock_time` 为 `HH:MM`。无记录时按「周五 00:00」处理。接口 `GET/PUT /api/weekly-setting`。|
|`students`|`id`|`id`, `stu_name`, `phone_number`|学生基础信息。`phone_number` 可为空，用于定时通知 @ 学生；新增/编辑学生与 Excel 导入（可选「手机号」列）均可维护。|
|`dorm`|`dorm_name`|`dorm_name`, `seq`, `phone_number`|寝室管理。`phone_number` 可为空，用于钉钉 @。|
|`police_style_records_single_subrecords`|`id`|`id`, `submit_date`, `student_name`, `content`, `score`, `include_weekly`|常规扣分记录。`include_weekly` 为数字：`0` 表示不计入区队周扣分，非 `0`（默认 `1`）表示计入。|
|`ownership_single_subrecords`|`(record_id, student_id)`|`record_id`, `student_id`|常规扣分记录与学生的认定关系。|
|`police_style_records_multi_subrecords`|`id`|`id`, `submit_date`, `dorm_name`, `content`, `score`|寝室整体差扣分主记录。|
|`subrecords_for_police_style_records_multi_subrecords`|`id`|`id`, `belongs_to`, `content`|寝室整体差子项。|
|`ownership_multi_subrecords`|`(subrecord_id, student_id)`|`subrecord_id`, `student_id`|寝室整体差子项与负责学生关系。|
|`daily_report_config`|`aes_key`|VPN/内网账号、密码、地址、播报时间、启用状态、自动入库、数据来源系统|每日播报配置。密码字段加密存储；`auto_import` 开启后每次日志入库自动导入常规扣分表；`system_type` 为 `0`（素拓系统，默认）或 `1`（信网学院督察分队警务化管理系统）。|
|`dingtalk_webbook_robots`|`robot_name`|`robot_name`, `dingtalk_webbook_url`, `dingtalk_webbook_password`, `set_status`, `aes_key`|钉钉机器人配置。URL 和加签密钥加密存储。|
|`daily_report_cache`|`id`|`id`, `response_raw`|播报抓取原始响应缓存。|
|`daily_report_log`|`(robot_name, op_time)`|`op_time`, `op_status`, `fetch_content`, `robot_name`, `raw_id`|播报日志，`raw_id` 指向原始响应缓存。|
|`daily_report_auto_run`|`run_key`|`run_key`, `op_time`|自动播报防重复执行记录。|
|`report_events`|`id`|`id`, `scheduled_time`, `status`, `content`, `logs`|定时通知。`status` 为 `0` 未播报／`1` 播报成功／`2` 播报失败；`content` 为播报内容（可含 `@手机号`），`logs` 逐行追加发送结果。|
|`report_event_to_robots`|`(report_id, report_robot_id)`|`report_id`, `report_robot_id`|定时通知与钉钉机器人的多对多关系，`report_id` 外键指向 `report_events(id)`，`report_robot_id` 外键指向 `dingtalk_webbook_robots(robot_name)`。|
|`squad`|`squad_name`|`squad_name`|当前区队名称（单列单行，默认空、需自行设置），用于每日通报表导入时过滤本区队记录。|

```SQL
CREATE TABLE squad (
        squad_name TEXT PRIMARY KEY
);

CREATE TABLE user (
        username TEXT PRIMARY KEY,
        password CHAR(32) NOT NULL,
        salt CHAR(16) NOT NULL
);

CREATE TABLE semester (
        semester_name VARCHAR(255) PRIMARY KEY,
        start_time TEXT,
        end_time TEXT
);

CREATE TABLE students (
        id CHAR(6) PRIMARY KEY,
        stu_name VARCHAR(10) NOT NULL,
        phone_number TEXT
);

CREATE TABLE dorm (
    dorm_name TEXT PRIMARY KEY,
    seq INT, phone_number TEXT
);

CREATE TABLE police_style_records_single_subrecords (
        id CHAR(32) PRIMARY KEY,
        submit_date TEXT,
        student_name VARCHAR(255),
        content TEXT,
        score REAL DEFAULT 0.0,
        include_weekly INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE ownership_single_subrecords (
        record_id CHAR(32),
        student_id CHAR(6),
        PRIMARY KEY (record_id, student_id),
        FOREIGN KEY (student_id) REFERENCES students(id),
        FOREIGN KEY (record_id) REFERENCES police_style_records_single_subrecords(id)
);

CREATE TABLE police_style_records_multi_subrecords (
    id CHAR(32) PRIMARY KEY,
    submit_date TEXT,
    dorm_name VARCHAR(255),
    content TEXT,
    score REAL DEFAULT 0.0
);

CREATE TABLE subrecords_for_police_style_records_multi_subrecords (
    id CHAR(32) PRIMARY KEY, 
    belongs_to CHAR(32), 
    content TEXT, 
    FOREIGN KEY (belongs_to) REFERENCES police_style_records_multi_subrecords(id)
);

CREATE TABLE ownership_multi_subrecords (
    subrecord_id CHAR(32), 
    student_id CHAR(6), 
    PRIMARY KEY (subrecord_id, student_id), 
    FOREIGN KEY (student_id) REFERENCES students(id), 
    FOREIGN KEY (subrecord_id) REFERENCES subrecords_for_police_style_records_multi_subrecords(id)
);

CREATE TABLE daily_report_config(
    aes_key BLOB PRIMARY KEY, 
    vpn_login_url TEXT, 
    username_vpn TEXT, 
    password_vpn BLOB, 
    vpn_police_style_server_url TEXT,
    username_police_style_server TEXT,
    password_police_style_server BLOB,
    fetch_time_everyday TEXT,
    set_status INT,
    auto_import INT DEFAULT 0
);

CREATE TABLE dingtalk_webbook_robots(
    robot_name TEXT PRIMARY KEY, 
    dingtalk_webbook_url BLOB, 
    dingtalk_webbook_password BLOB, 
    set_status INT, aes_key BLOB, 
    FOREIGN KEY(aes_key) REFERENCES daily_report_config(aes_key)
);

CREATE TABLE daily_report_cache(
    id TEXT PRIMARY KEY, 
    response_raw TEXT
);

CREATE TABLE daily_report_auto_run(
    run_key TEXT PRIMARY KEY, 
    op_time TEXT
);

CREATE TABLE daily_report_log(
    op_time TEXT,
    op_status TEXT,
    fetch_content TEXT,
    robot_name TEXT,
    raw_id TEXT,
    PRIMARY KEY(robot_name,op_time),
    FOREIGN KEY(robot_name) REFERENCES dingtalk_webbook_robots(robot_name),
    FOREIGN KEY(raw_id) REFERENCES daily_report_cache(id)
);

CREATE TABLE report_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    scheduled_time TEXT,
    status INT NOT NULL DEFAULT 0,
    content TEXT,
    logs TEXT
);

CREATE TABLE report_event_to_robots (
    report_id INTEGER,
    report_robot_id TEXT,
    PRIMARY KEY (report_id, report_robot_id),
    FOREIGN KEY (report_id) REFERENCES report_events(id) ON DELETE CASCADE,
    FOREIGN KEY (report_robot_id) REFERENCES dingtalk_webbook_robots(robot_name)
);
```

E\-R图

![E-R图](https://yhypzc.github.io/posts/%E7%BA%AA%E6%A3%80%E5%B7%A5%E4%BD%9C%E5%8F%B0(PoliceStyleWorkspace)%E6%8A%80%E6%9C%AF%E6%96%87%E6%A1%A3/%E5%9B%BE%E7%89%87%E5%92%8C%E9%99%84%E4%BB%B6/ER.png)



## **构建**

Web 前端要求 Node\.js 20\.19 或更高版本，包管理器用 pnpm（锁文件为 `web/pnpm-lock.yaml`）。构建前端：

```PowerShell
cd web
pnpm install
pnpm build
cd ..
```

构建 Go 服务：

```PowerShell
go mod tidy
go build -ldflags="-H windowsgui -s -w" -o PoliceStyleWorkspace/bin/police-style-workspace-server.exe .
strip PoliceStyleWorkspace/bin/police-style-workspace-server.exe
upx -9 PoliceStyleWorkspace/bin/police-style-workspace-server.exe
```

发布构建的体积（`build.bat` 走的就是这条链）：

| 步骤 | 大小 |
|---|---|
| `go build`（默认，带符号表 + DWARF） | 24.02 MB |
| `-ldflags="-s -w"` | 17.48 MB |
| `+ strip` | 17.48 MB（`-s` 已去掉 COFF 符号表，strip 只剩 512 字节可去掉） |
| `+ upx -9` | **6.50 MB** |

- `build.bat` 一键跑完「前端 → Go 服务 → EUI GUI → strip → upx」，结尾会 `taskkill` 掉正在运行的服务端/GUI，所以构建完要手动重启服务。两个环境坑：① `build.bat` 必须存成 **CRLF + GBK** —— 存成 LF + UTF-8 会让 cmd 按字节偏移解析错位，报出一堆 `'ons' is not recognized` 之类的假错误（`rem` 行里的 `->` 也会被当成重定向生成怪文件）；② `web/pnpm-lock.yaml` 仍是 `lockfileVersion: 6.0`，pnpm 11 会判为不兼容并试图清空 `node_modules` 重装（无 TTY 时直接中止），脚本里因此用 `pnpm --config.verify-deps-before-run=false build` 跳过运行前的依赖校验（依赖已装好，不动版本）。
- **服务端是纯 Go，不存在"静态链接的第三方库"可拆成 DLL**：SQLite 用的是纯 Go 转译实现（`modernc.org/sqlite`，不链接 C 的 libsqlite3），excelize / golang.org/x/sys 同样是纯 Go。那 17 MB 是 Go 运行时与标准库本身，Go 链接器也不支持把运行时/标准库拆成 DLL，所以 `lib/` 目录对服务端没有内容可放——它的导入表里只有 `kernel32`、`ws2_32` 这类 Windows 系统 DLL。
- **真正带一堆静态库的是 GUI**（`gui/CMakeLists.txt` 用了 `-static -static-libgcc -static-libstdc++`，EUI-NEO 的 freetype/harfbuzz/libpng/glfw/zlib 都以 `.a` 链了进去）。要改成动态链接需把 vendored 依赖按 shared 编译、把 DLL 放进 `lib/`，并解决 Windows 只在 exe 所在目录与 PATH 里找 DLL 的问题（需 `SetDllDirectory` 或 manifest），收益有限、风险不小，故沿用静态链接。
- `-s -w` 只去掉 DWARF 与符号表，**不影响日志里的 `文件:行号`**：`log.Lshortfile` 依赖的是 pclntab（未被删除），实测发布版输出的 `main.go:193` 与源码行号一致，panic 栈里的函数名/行号同样保留。代价是 gdb/delve 这类需要符号的调试器用不了。

GUI 使用 MinGW 构建 EUI\-NEO，目标为 Windows GUI 子系统：

```PowerShell
cmake -S gui -B gui/build-eui -G "MinGW Makefiles" -DCMAKE_C_COMPILER=gcc -DCMAKE_CXX_COMPILER=g++ -DCMAKE_BUILD_TYPE=Release
cmake --build gui/build-eui --parallel 4
Copy-Item gui/build-eui/police-style-workspace-gui.exe PoliceStyleWorkspace/bin/
```

## **运行**

```PowerShell
.\PoliceStyleWorkspace\bin\police-style-workspace-server.exe -port 3456
.\PoliceStyleWorkspace\bin\police-style-workspace-gui.exe
```

服务器首次启动会输出 `[系统] 初始密码: <明文密码>`。GUI 会自动搜索本地服务器；未运行时可使用“启动服务器”按钮。发布产物位于 `PoliceStyleWorkspace/`，运行数据位于其 `bin/` 同级目录：

- `databases/police_style.db`

- `config/`

- `log/server.log`

- `scripts/server-watchdog.vbs`

GUI 首次启动会生成 `scripts/server-watchdog.vbs` 并注册系统任务。任务每分钟确保无窗口 VBS 监控器存在；VBS 发现服务端消失后等待 1 分钟，再次确认仍未运行才启动。GUI 通过本机命名管道实时接收服务器终端流，支持滚动、框选和 `Ctrl+C` 复制。

## **上游源码**

参考第三方源码保存在 `third_party/`：

- `art-design-pro`：Web 工程导入其样式入口和登录页样式。

https://github\.com/Daymychen/art\-design\-pro

- `EUI-NEO`：GUI 通过 CMake `add_subdirectory` 静态链接。

https://github\.com/sudoevolve/EUI\-NEO

- `Watch-On-Windows`：`gui/src/WatchCapture.cpp` 基于其管道捕获实现改造。

https://github\.com/zmyme/Watch\-On\-Windows

各上游许可证保留在对应目录中。



