import type { PlanKey } from './plans'
import { SUPPORTED_LOCALES, type SiteLocale } from './locales.ts'

/** 证言支持的语言，与站点 locale 共用同一份清单 */
export type TestimonialLocale = SiteLocale

export const TESTIMONIAL_LOCALES = SUPPORTED_LOCALES

export interface TestimonialCopy {
  /** 化名（不用真名，也不用真实公司） */
  name: string
  /** 身份 + 城市 */
  role: string
  /** 引文正文，说一件具体的事，不写「非常满意」这类空话 */
  quote: string
}

export interface Testimonial {
  /** 稳定 id，与语言无关 */
  id: string
  /** 这位用户订阅的档位，卡片角标直接读 home.plans.<plan>.name */
  plan: PlanKey
  /** 编造数据标记：换真评论时逐条删掉这个字段，删完即可移除类型里的它 */
  placeholder: true
  copy: Record<TestimonialLocale, TestimonialCopy>
}

/**
 * 首页证言墙数据。
 *
 * 全部为占位内容（placeholder: true），不对应真实客户；上线前应替换为真实评价
 * 或整段下线。写作口径与首页正文对齐：不写星级、不挂真实公司 logo、不使用绝对化
 * 用语、不做未指名竞品的横向对比，也不承诺产品不具备的能力（自动续期、客服响应
 * 时效、专属售后通道、零故障之类）——站点只承诺「自动交付通常 1 分钟内、人工
 * 处理工作时间内 12 小时」与「订阅期内失效可在订单页提交售后」。
 */
export const TESTIMONIALS: Testimonial[] = [
  {
    id: 't-01',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '王磊',
        role: '高中教师 · 南京',
        quote: '以前改一节公开课要熬两天，现在把大纲丢给它，十分钟出三版，我挑一版再改。付款后基本一分钟内就能用。',
      },
      'zh-TW': {
        name: '王磊',
        role: '高中教師 · 南京',
        quote: '以前改一堂公開課要熬兩天，現在把大綱丟給它，十分鐘出三版，我挑一版再改。付款後基本一分鐘內就能用。',
      },
      'en-US': {
        name: 'Wang Lei',
        role: 'High-school teacher · Nanjing',
        quote: 'A single lesson deck used to cost me two late nights. Now I hand over the outline and pick from three drafts in ten minutes. Delivery landed within a minute of paying.',
      },
    },
  },
  {
    id: 't-02',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '林一舟',
        role: 'UI 设计师 · 杭州',
        quote: '配色方案和文案初稿先让它跑一遍，我只做判断。一个月一百多块，比我单独找人写一次文案便宜。',
      },
      'zh-TW': {
        name: '林一舟',
        role: 'UI 設計師 · 杭州',
        quote: '配色方案和文案初稿先讓它跑一遍，我只做判斷。一個月一百多元，比我單獨找人寫一次文案便宜。',
      },
      'en-US': {
        name: 'Lin Yizhou',
        role: 'UI designer · Hangzhou',
        quote: 'It drafts the palette options and first-pass copy, and I make the calls. Just over ¥100 a month is cheaper than hiring a copywriter once.',
      },
    },
  },
  {
    id: 't-03',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '张悦',
        role: '自由撰稿人 · 成都',
        quote: '截稿前一天最容易崩，它帮我把采访录音的要点理成结构，剩下我自己落笔。这周赶稿全靠它撑着。',
      },
      'zh-TW': {
        name: '張悅',
        role: '自由撰稿人 · 成都',
        quote: '截稿前一天最容易慌，它幫我把採訪錄音的重點整理成結構，剩下我自己落筆。這週趕稿都靠它撐著。',
      },
      'en-US': {
        name: 'Zhang Yue',
        role: 'Freelance writer · Chengdu',
        quote: "The day before a deadline is when I fall apart. It turns my interview recordings into a structure and I write from there. It carried me through this week's rush.",
      },
    },
  },
  {
    id: 't-04',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '刘畅',
        role: '产品经理 · 深圳',
        quote: '需求文档、竞品拆解、会议纪要，一天里一半的重复写作都交给它。额度对个人刚好，不够再升一档。',
      },
      'zh-TW': {
        name: '劉暢',
        role: '產品經理 · 深圳',
        quote: '需求文件、競品拆解、會議紀要，一天裡一半的重複寫作都交給它。額度對個人剛好，不夠再升級方案。',
      },
      'en-US': {
        name: 'Liu Chang',
        role: 'Product manager · Shenzhen',
        quote: 'Specs, competitor teardowns, meeting notes — half of my repeated writing goes through it now. The quota suits one person; I will move up a tier when it stops being enough.',
      },
    },
  },
  {
    id: 't-05',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '何雨桐',
        role: '在读研究生 · 武汉',
        quote: '读英文论文先让它出一版中文摘要，判断这篇值不值得精读，省下的时间够我多看三篇。',
      },
      'zh-TW': {
        name: '何雨桐',
        role: '就讀研究所 · 武漢',
        quote: '讀英文論文先讓它出一版中文摘要，判斷這篇值不值得精讀，省下的時間夠我多看三篇。',
      },
      'en-US': {
        name: 'He Yutong',
        role: 'Graduate student · Wuhan',
        quote: 'It gives me a Chinese summary before I commit to a close read of an English paper, so I can triage quickly. The time that saves buys me three more papers.',
      },
    },
  },
  {
    id: 't-06',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '江晓雯',
        role: '自媒体作者 · 广州',
        quote: '一条视频的脚本、标题、封面文案能连着出，改到我满意为止。有问题在订单页留言，回复都有交代。',
      },
      'zh-TW': {
        name: '江曉雯',
        role: '自媒體作者 · 廣州',
        quote: '一支影片的腳本、標題、封面文案能連著出，改到我滿意為止。有問題從訂單頁留言，回覆都有交代。',
      },
      'en-US': {
        name: 'Jiang Xiaowen',
        role: 'Independent video creator · Guangzhou',
        quote: 'Script, title and thumbnail copy for one video come out in one go, and I keep iterating until I like it. Questions I leave from the order page always get a reply.',
      },
    },
  },
  {
    id: 't-07',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '郑凯',
        role: '创业公司创始人 · 苏州',
        quote: '先买 Plus 试了一个月，够用就续了。订单凭证能直接下载，报销没再折腾过。',
      },
      'zh-TW': {
        name: '鄭凱',
        role: '創業公司創辦人 · 蘇州',
        quote: '先買 Plus 試了一個月，夠用就續了。訂單憑證能直接下載，報帳不用再跑流程。',
      },
      'en-US': {
        name: 'Zheng Kai',
        role: 'Startup founder · Suzhou',
        quote: 'Bought Plus for a month to try it, kept it because it was enough. The order receipt downloads straight from the order page, so expense claims stopped being a chore.',
      },
    },
  },
  {
    id: 't-08',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '沈嘉伟',
        role: '全栈工程师 · 北京',
        quote: '代码审查和迁移脚本是我用得最多的两个场景。上下文给足，它能指出我自己漏掉的边界条件。',
      },
      'zh-TW': {
        name: '沈嘉偉',
        role: '全端工程師 · 北京',
        quote: '程式碼審查和遷移腳本是我用得最多的兩個場景。上下文給足，它能指出我自己漏掉的邊界條件。',
      },
      'en-US': {
        name: 'Shen Jiawei',
        role: 'Full-stack engineer · Beijing',
        quote: 'Code review and migration scripts are my two main uses. Given enough context it catches the edge cases I skipped myself.',
      },
    },
  },
  {
    id: 't-09',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '顾明',
        role: '独立开发者 · 厦门',
        quote: '一个人做产品，从数据库设计到落地页文案都是它陪着。Pro 的额度让我一整天不用省着用。',
      },
      'zh-TW': {
        name: '顧明',
        role: '獨立開發者 · 廈門',
        quote: '一個人做產品，從資料庫設計到落地頁文案都是它陪著。Pro 的額度讓我一整天不用省著用。',
      },
      'en-US': {
        name: 'Gu Ming',
        role: 'Indie developer · Xiamen',
        quote: 'Building a product alone, it is with me from schema design to landing-page copy. The Pro quota means I never ration prompts during the day.',
      },
    },
  },
  {
    id: 't-10',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '唐睿',
        role: '算法工程师 · 上海',
        quote: '调参思路、论文复现、报错定位，三个窗口同时开着问。用起来响应跟手，基本不用等。',
      },
      'zh-TW': {
        name: '唐睿',
        role: '演算法工程師 · 上海',
        quote: '調參數的思路、論文復現、報錯定位，三個視窗同時開著問。用起來回應跟手，基本上不用等。',
      },
      'en-US': {
        name: 'Tang Rui',
        role: 'Algorithm engineer · Shanghai',
        quote: 'Tuning ideas, paper reproduction and stack-trace triage, all in three windows at once. Responses keep up with me, and I am rarely left waiting.',
      },
    },
  },
  {
    id: 't-11',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '黄敏',
        role: '数据工程师 · 西安',
        quote: '把一堆脏 SQL 丢进去让它重写成能跑的，再让它解释为什么慢，测试就顺手补上了。',
      },
      'zh-TW': {
        name: '黃敏',
        role: '資料工程師 · 西安',
        quote: '把一堆髒 SQL 丟進去讓它重寫成能跑的，再讓它解釋為什麼慢，測試就順手補上了。',
      },
      'en-US': {
        name: 'Huang Min',
        role: 'Data engineer · Xi’an',
        quote: 'I drop in a pile of messy SQL, get it rewritten into something that runs, then ask why it was slow. The time I save goes into tests.',
      },
    },
  },
  {
    id: 't-12',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '韩振宇',
        role: '运维工程师 · 天津',
        quote: '线上报警的时候最需要它，日志贴进去直接给排查顺序。夜里赶工也一样，随时贴上日志就能查。',
      },
      'zh-TW': {
        name: '韓振宇',
        role: '維運工程師 · 天津',
        quote: '線上告警的時候最需要它，日誌貼進去直接給檢查順序。夜裡趕工也一樣，隨時貼上日誌就能查。',
      },
      'en-US': {
        name: 'Han Zhenyu',
        role: 'Site reliability engineer · Tianjin',
        quote: 'When an alert fires it is the first thing I open: paste the logs, get an order to check things in. Late-night firefighting is the same — the logs go in whenever I have them.',
      },
    },
  },
  {
    id: 't-13',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '赵鹏',
        role: '独立游戏开发者 · 长沙',
        quote: '剧情分支和数值表靠它批量生成，我再手工收一遍。以前这种活得外包出去。',
      },
      'zh-TW': {
        name: '趙鵬',
        role: '獨立遊戲開發者 · 長沙',
        quote: '劇情分支和數值表靠它批次產生，我再手工收一遍。以前這種活得外包出去。',
      },
      'en-US': {
        name: 'Zhao Peng',
        role: 'Indie game developer · Changsha',
        quote: 'Branching dialogue and the numeric tables get generated in bulk, and I do a manual pass on top. I used to outsource exactly this.',
      },
    },
  },
  {
    id: 't-14',
    plan: 'pro200',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '段伟',
        role: '资深后端工程师 · 上海',
        quote: '一天几百轮对话，Pro 200 的额度刚好卡在我不需要去想它的程度。偶尔失败重试也没什么感觉。',
      },
      'zh-TW': {
        name: '段偉',
        role: '資深後端工程師 · 上海',
        quote: '一天幾百輪對話，Pro 200 的額度剛好卡在我不需要去想它的程度。偶爾失敗重試也沒什麼感覺。',
      },
      'en-US': {
        name: 'Duan Wei',
        role: 'Senior backend engineer · Shanghai',
        quote: 'A few hundred exchanges a day, and the Pro 200 quota sits right where I stop thinking about it. The occasional retry is invisible.',
      },
    },
  },
  {
    id: 't-15',
    plan: 'pro200',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '罗嘉诚',
        role: 'AI 应用创业者 · 北京',
        quote: '做原型的节奏是小时级的，额度不够会直接打断思路。换到 200 之后，我没再为这件事分心。',
      },
      'zh-TW': {
        name: '羅嘉誠',
        role: 'AI 應用創業者 · 北京',
        quote: '做原型的節奏是小時級的，額度不夠會直接打斷思路。換到 200 之後，我沒再為這件事分心。',
      },
      'en-US': {
        name: 'Luo Jiacheng',
        role: 'AI product founder · Beijing',
        quote: 'Prototyping moves in hours; running out of quota cuts the thread. Since moving to 200 I have not had to think about it once.',
      },
    },
  },
  {
    id: 't-16',
    plan: 'pro200',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '徐文博',
        role: '科研人员 · 合肥',
        quote: '文献综述、实验设计、审稿意见回复，一条链路走完。长文档处理比我预期的稳。',
      },
      'zh-TW': {
        name: '徐文博',
        role: '科研人員 · 合肥',
        quote: '文獻回顧、實驗設計、審稿意見回覆，一條鏈路走完。長文件處理比我預期的穩。',
      },
      'en-US': {
        name: 'Xu Wenbo',
        role: 'Research scientist · Hefei',
        quote: 'Literature review, experiment design, response to reviewers — one continuous chain. It holds up on long documents better than I expected.',
      },
    },
  },
  {
    id: 't-17',
    plan: 'pro200',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '简志远',
        role: '技术负责人 · 杭州',
        quote: '白天写代码晚上写方案，一天上百次调用。用下来没碰到明显卡顿，尖峰时段也算顺畅。',
      },
      'zh-TW': {
        name: '簡志遠',
        role: '技術負責人 · 杭州',
        quote: '白天寫程式晚上寫方案，一天上百次呼叫。用下來沒碰到明顯卡頓，尖峰時段也算順暢。',
      },
      'en-US': {
        name: 'Jian Zhiyuan',
        role: 'Engineering lead · Hangzhou',
        quote: 'Code by day, proposals by night, a hundred calls a day. No noticeable stalls so far, and peak hours have held up fine.',
      },
    },
  },
  {
    id: 't-18',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '吴迪',
        role: '设计工作室合伙人 · 广州',
        quote: '工作室的视觉提案基本由我一个人出，客户临时改需求是常态。Pro 500 让我一天能出三版，不用排期。',
      },
      'zh-TW': {
        name: '吳迪',
        role: '設計工作室合夥人 · 廣州',
        quote: '工作室的視覺提案基本由我一個人出，客戶臨時改需求是常態。Pro 500 讓我一天能出三版，不用等預約時程。',
      },
      'en-US': {
        name: 'Wu Di',
        role: 'Design studio partner · Guangzhou',
        quote: 'I am the only one producing visual proposals here, and clients change their minds constantly. With Pro 500 I ship three directions a day instead of booking time.',
      },
    },
  },
  {
    id: 't-19',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '邵川',
        role: '外包项目负责人 · 郑州',
        quote: '同时跑五个项目的文档、排期、验收清单都在这上面写。售后从订单页提交，跟进记录一直能查到。',
      },
      'zh-TW': {
        name: '邵川',
        role: '外包專案負責人 · 鄭州',
        quote: '同時跑五個專案的檔案、排期、驗收清單都在這上面寫。售後從訂單頁提交，處理進度一直查得到。',
      },
      'en-US': {
        name: 'Shao Chuan',
        role: 'Outsourcing delivery lead · Zhengzhou',
        quote: 'Five projects at once: docs, schedules, acceptance checklists, all written here. After-sales requests go in from the order page, and the thread stays traceable.',
      },
    },
  },
  {
    id: 't-20',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '卢建华',
        role: 'AI 课程讲师 · 南京',
        quote: '上课演示不能卡也不能断。这学期几次演示用下来，临场还算稳。',
      },
      'zh-TW': {
        name: '盧建華',
        role: 'AI 課程講師 · 南京',
        quote: '上課演示不能卡也不能斷。這學期幾次演示用下來，臨場還算順穩。',
      },
      'en-US': {
        name: 'Lu Jianhua',
        role: 'AI course instructor · Nanjing',
        quote: 'Live demos in class cannot stutter or drop. Across a few sessions this semester it has held up in front of a room.',
      },
    },
  },
  {
    id: 't-21',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '周凯',
        role: '硬件产品经理 · 深圳',
        quote: '固件文档、测试报告、给海外客户的邮件都是它先起一版。出差路上用手机也能接上，进度不等人。',
      },
      'zh-TW': {
        name: '周凱',
        role: '硬體產品經理 · 深圳',
        quote: '韌體文件、測試報告、給海外客戶的郵件都是它先起一版。出差路上用手機也能接上，進度不等人。',
      },
      'en-US': {
        name: 'Zhou Kai',
        role: 'Hardware product manager · Shenzhen',
        quote: 'Firmware docs, test reports, emails to overseas customers — it writes the first version of all of them. On the road I pick it up on my phone and the schedule holds.',
      },
    },
  },
]