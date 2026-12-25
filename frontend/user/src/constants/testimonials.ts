import type { PlanKey } from './plans'

/** 证言支持的语言，与站点 locale 一致 */
export type TestimonialLocale = 'zh-CN' | 'zh-TW' | 'en-US'

export const TESTIMONIAL_LOCALES: TestimonialLocale[] = ['zh-CN', 'zh-TW', 'en-US']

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
 * 或整段下线。刻意不写星级、不挂真实公司 logo、不使用绝对化用语，也不承诺
 * 产品并不具备的能力（多席位共用、24 小时人工客服等）。
 */
export const TESTIMONIALS: Testimonial[] = [
  {
    id: 't-01',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '陈默',
        role: '高中教师 · 南京',
        quote: '以前改一节公开课的课件要熬两天，现在把大纲丢给它，十分钟出三版，我挑一版再改。付款后不到一分钟就能用。',
      },
      'zh-TW': {
        name: '陳默',
        role: '高中教師 · 南京',
        quote: '以前改一堂公開課的課件要熬兩天，現在把大綱丟給它，十分鐘出三版，我挑一版再改。付款後不到一分鐘就能用。',
      },
      'en-US': {
        name: 'Chen Mo',
        role: 'High-school teacher · Nanjing',
        quote: 'A single lesson deck used to cost me two late nights. Now I hand over the outline and pick from three drafts in ten minutes. It was live less than a minute after payment.',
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
        quote: '配色方案和文案初稿先讓它跑一遍，我只做判斷。一個月一百多塊，比我單獨找人寫一次文案便宜。',
      },
      'en-US': {
        name: 'Lin Yizhou',
        role: 'UI designer · Hangzhou',
        quote: 'It drafts the palette options and first-pass copy, and I make the calls. A little over a hundred yuan a month is cheaper than hiring a copywriter once.',
      },
    },
  },
  {
    id: 't-03',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '苏晚',
        role: '自由撰稿人 · 成都',
        quote: '截稿前一天最容易崩，它帮我把采访录音的要点理成结构，剩下我自己落笔。续期是自动的，没断过。',
      },
      'zh-TW': {
        name: '蘇晚',
        role: '自由撰稿人 · 成都',
        quote: '截稿前一天最容易崩，它幫我把採訪錄音的重點理成結構，剩下我自己落筆。續期是自動的，沒斷過。',
      },
      'en-US': {
        name: 'Su Wan',
        role: 'Freelance writer · Chengdu',
        quote: 'The day before a deadline is when I fall apart. It turns my interview recordings into a structure and I write from there. Renewal is automatic, so I have never been cut off.',
      },
    },
  },
  {
    id: 't-04',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '周叙',
        role: '产品经理 · 深圳',
        quote: '需求文档、竞品拆解、会议纪要，一天里一半的重复写作都交给它。额度对个人刚好，不够再升档。',
      },
      'zh-TW': {
        name: '周敘',
        role: '產品經理 · 深圳',
        quote: '需求文件、競品拆解、會議紀要，一天裡一半的重複寫作都交給它。額度對個人剛好，不夠再升檔。',
      },
      'en-US': {
        name: 'Zhou Xu',
        role: 'Product manager · Shenzhen',
        quote: 'Specs, competitor teardowns, meeting notes — half of my repeated writing goes through it now. The quota fits one person, and upgrading is one click when it does not.',
      },
    },
  },
  {
    id: 't-05',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '何棠',
        role: '在读研究生 · 武汉',
        quote: '读英文论文先让它出一版中文摘要，判断这篇值不值得精读，省下的时间够我多看三篇。',
      },
      'zh-TW': {
        name: '何棠',
        role: '在讀研究生 · 武漢',
        quote: '讀英文論文先讓它出一版中文摘要，判斷這篇值不值得精讀，省下的時間夠我多看三篇。',
      },
      'en-US': {
        name: 'He Tang',
        role: 'Graduate student · Wuhan',
        quote: 'It gives me a Chinese summary of an English paper first, so I can tell whether it deserves a close read. The time I save buys me three more papers.',
      },
    },
  },
  {
    id: 't-06',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '江野',
        role: '自媒体作者 · 广州',
        quote: '一条视频的脚本、标题、封面文案能连着出，改到我满意为止。客服回得也快，工作日基本半小时内。',
      },
      'zh-TW': {
        name: '江野',
        role: '自媒體作者 · 廣州',
        quote: '一支影片的腳本、標題、封面文案能連著出，改到我滿意為止。客服回得也快，工作日基本半小時內。',
      },
      'en-US': {
        name: 'Jiang Ye',
        role: 'Independent video creator · Guangzhou',
        quote: 'Script, title and thumbnail copy for one video come out in one go, and I keep iterating until I like it. Support answered within half an hour on a weekday.',
      },
    },
  },
  {
    id: 't-07',
    plan: 'plus',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '郑观',
        role: '创业公司创始人 · 苏州',
        quote: '先买 Plus 试了一个月，够用就续了。订单凭证能直接下载，报销没再折腾过。',
      },
      'zh-TW': {
        name: '鄭觀',
        role: '創業公司創辦人 · 蘇州',
        quote: '先買 Plus 試了一個月，夠用就續了。訂單憑證能直接下載，報銷沒再折騰過。',
      },
      'en-US': {
        name: 'Zheng Guan',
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
        name: '沈亦',
        role: '全栈工程师 · 北京',
        quote: '代码审查和迁移脚本是我用得最多的两个场景。上下文给足，它能指出我自己漏掉的边界条件。',
      },
      'zh-TW': {
        name: '沈亦',
        role: '全端工程師 · 北京',
        quote: '程式碼審查和遷移腳本是我用得最多的兩個場景。上下文給足，它能指出我自己漏掉的邊界條件。',
      },
      'en-US': {
        name: 'Shen Yi',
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
        name: '顾承',
        role: '独立开发者 · 厦门',
        quote: '一个人做产品，从数据库设计到落地页文案都是它陪着。Pro 的额度让我一整天不用省着用。',
      },
      'zh-TW': {
        name: '顧承',
        role: '獨立開發者 · 廈門',
        quote: '一個人做產品，從資料庫設計到著陸頁文案都是它陪著。Pro 的額度讓我一整天不用省著用。',
      },
      'en-US': {
        name: 'Gu Cheng',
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
        name: '唐错',
        role: '算法工程师 · 上海',
        quote: '调参思路、论文复现、报错定位，三个窗口同时开着问。响应比之前用的那家快，基本不用等。',
      },
      'zh-TW': {
        name: '唐錯',
        role: '演算法工程師 · 上海',
        quote: '調參思路、論文復現、報錯定位，三個視窗同時開著問。回應比之前用的那家快，基本不用等。',
      },
      'en-US': {
        name: 'Tang Cuo',
        role: 'Algorithm engineer · Shanghai',
        quote: 'Tuning ideas, paper reproduction and stack-trace triage, all in three windows at once. Faster responses than the service I used before, with no real waiting.',
      },
    },
  },
  {
    id: 't-11',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '白露',
        role: '数据工程师 · 西安',
        quote: '把一堆脏 SQL 丢进去让它重写成能跑的，再让它解释为什么慢。省下的时间够我补测试。',
      },
      'zh-TW': {
        name: '白露',
        role: '資料工程師 · 西安',
        quote: '把一堆髒 SQL 丟進去讓它重寫成能跑的，再讓它解釋為什麼慢。省下的時間夠我補測試。',
      },
      'en-US': {
        name: 'Bai Lu',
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
        name: '韩琢',
        role: '运维工程师 · 天津',
        quote: '线上报警的时候最需要它，日志贴进去直接给排查顺序。凌晨三点也一样，不用等人。',
      },
      'zh-TW': {
        name: '韓琢',
        role: '維運工程師 · 天津',
        quote: '線上告警的時候最需要它，日誌貼進去直接給排查順序。凌晨三點也一樣，不用等人。',
      },
      'en-US': {
        name: 'Han Zhuo',
        role: 'Site reliability engineer · Tianjin',
        quote: 'When an alert fires it is the first thing I open: paste the logs, get an order to check things in. At 3 a.m. it is the same — nobody to wait for.',
      },
    },
  },
  {
    id: 't-13',
    plan: 'pro100',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '温故',
        role: '独立游戏开发者 · 长沙',
        quote: '剧情分支和数值表靠它批量生成，我再手工收一遍。以前这种活儿得外包出去。',
      },
      'zh-TW': {
        name: '溫故',
        role: '獨立遊戲開發者 · 長沙',
        quote: '劇情分支和數值表靠它批次生成，我再手工收一遍。以前這種活得外包出去。',
      },
      'en-US': {
        name: 'Wen Gu',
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
        name: '段其',
        role: '资深后端工程师 · 上海',
        quote: '一天几百轮对话，Pro 200 的额度刚好卡在我不需要去想它的程度。偶尔失败重试也没什么感觉。',
      },
      'zh-TW': {
        name: '段其',
        role: '資深後端工程師 · 上海',
        quote: '一天幾百輪對話，Pro 200 的額度剛好卡在我不需要去想它的程度。偶爾失敗重試也沒什麼感覺。',
      },
      'en-US': {
        name: 'Duan Qi',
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
        name: '罗青',
        role: 'AI 应用创业者 · 北京',
        quote: '做原型的节奏是小时级的，额度不够会直接打断思路。升到 200 之后，我没再为这件事分心。',
      },
      'zh-TW': {
        name: '羅青',
        role: 'AI 應用創業者 · 北京',
        quote: '做原型的節奏是小時級的，額度不夠會直接打斷思路。升到 200 之後，我沒再為這件事分心。',
      },
      'en-US': {
        name: 'Luo Qing',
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
        name: '徐砚',
        role: '科研人员 · 合肥',
        quote: '文献综述、实验设计、审稿意见回复，一条链路走完。长文档处理比我预期的稳。',
      },
      'zh-TW': {
        name: '徐硯',
        role: '科研人員 · 合肥',
        quote: '文獻回顧、實驗設計、審稿意見回覆，一條鏈路走完。長文件處理比我預期的穩。',
      },
      'en-US': {
        name: 'Xu Yan',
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
        name: '简宁',
        role: '技术负责人 · 杭州',
        quote: '白天写代码晚上写方案，一天上百次调用。高峰时段也稳，没遇到过掉线。',
      },
      'zh-TW': {
        name: '簡寧',
        role: '技術負責人 · 杭州',
        quote: '白天寫程式晚上寫方案，一天上百次呼叫。高峰時段也穩，沒遇到過斷線。',
      },
      'en-US': {
        name: 'Jian Ning',
        role: 'Engineering lead · Hangzhou',
        quote: 'Code by day, proposals by night, a hundred calls a day. Peak hours have been steady; I have not been dropped once.',
      },
    },
  },
  {
    id: 't-18',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '麦冬',
        role: '设计工作室合伙人 · 广州',
        quote: '工作室的视觉提案基本由我一个人出，客户临时改需求是常态。Pro 500 让我一天能出三版，不用排期。',
      },
      'zh-TW': {
        name: '麥冬',
        role: '設計工作室合夥人 · 廣州',
        quote: '工作室的視覺提案基本由我一個人出，客戶臨時改需求是常態。Pro 500 讓我一天能出三版，不用排期。',
      },
      'en-US': {
        name: 'Mai Dong',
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
        quote: '同时跑五个项目的文档、排期、验收清单都在这上面写。售后有专门通道，问题当天能闭环。',
      },
      'zh-TW': {
        name: '邵川',
        role: '外包專案負責人 · 鄭州',
        quote: '同時跑五個專案的文件、排期、驗收清單都在這上面寫。售後有專門通道，問題當天能閉環。',
      },
      'en-US': {
        name: 'Shao Chuan',
        role: 'Delivery lead, outsourcing studio · Zhengzhou',
        quote: 'Five projects at once: docs, schedules, acceptance checklists, all written here. The dedicated support channel closed my last issue the same day.',
      },
    },
  },
  {
    id: 't-20',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '卢见',
        role: 'AI 课程讲师 · 南京',
        quote: '上课演示不能卡也不能断。用了一个学期，没在学员面前掉过链子。',
      },
      'zh-TW': {
        name: '盧見',
        role: 'AI 課程講師 · 南京',
        quote: '上課演示不能卡也不能斷。用了一個學期，沒在學員面前掉過鏈子。',
      },
      'en-US': {
        name: 'Lu Jian',
        role: 'AI course instructor · Nanjing',
        quote: 'Live demos in class cannot stutter or drop. A full semester in, it has not let me down in front of a room.',
      },
    },
  },
  {
    id: 't-21',
    plan: 'pro500',
    placeholder: true,
    copy: {
      'zh-CN': {
        name: '程颐',
        role: '硬件创业团队 · 深圳',
        quote: '固件文档、测试报告、给海外客户的邮件都是它先起一版。出差路上用手机也能接上，进度不等人。',
      },
      'zh-TW': {
        name: '程頤',
        role: '硬體創業團隊 · 深圳',
        quote: '韌體文件、測試報告、給海外客戶的信件都是它先起一版。出差路上用手機也能接上，進度不等人。',
      },
      'en-US': {
        name: 'Cheng Yi',
        role: 'Hardware startup team · Shenzhen',
        quote: 'Firmware docs, test reports, emails to overseas customers — it writes the first version of all of them. On the road I pick it up on my phone and the schedule holds.',
      },
    },
  },
]