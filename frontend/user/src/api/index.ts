// Re-export client instances and ApiResponse
export { api, userApi } from './client'
export type { ApiResponse } from './client'

// 订阅充值（gpt_recharge）前台接口，注入真实 client
import { api as rechargeClient } from './client'
import { createGptRechargeAPI } from './gptRecharge.ts'
export const gptRechargeAPI = createGptRechargeAPI(rechargeClient)
export { parsePlanCatalog } from './gptRecharge.ts'
export type {
  RechargePlanItem,
  RechargeOrderSummary,
  RechargeSessionResult,
  RechargeAccountSnapshot,
  GptRechargeAPI,
} from './gptRecharge.ts'

// Re-export all types
export type {
    UserProfileData,
    PublicMemberLevel,
    UpdateUserProfilePayload,
    UserLoginLogItem,
    SendChangeEmailCodePayload,
    ChangeEmailPayload,
    ChangeUserPasswordPayload,
    TelegramAuthPayload,
    TelegramMiniAppAuthPayload,
    TelegramBindingData,
    GoogleCredentialPayload,
    GoogleBindingData,
    WalletAccountData,
    WalletTransactionData,
    WalletRechargePayload,
    WalletRechargeOrderData,
    WalletRechargeResult,
    GiftCardRedeemResult,
    AffiliateDashboardData,
    AffiliateCommissionData,
    AffiliateWithdrawData,
    AffiliateWithdrawApplyPayload,
    ResellerProfileSummaryData,
    ResellerManagementProfileData,
    ResellerDomainData,
    ResellerManagementSnapshotData,
    ResellerApplyPayload,
    ResellerDefaultMarkupPayload,
    ResellerCustomDomainPayload,
    ResellerLocalizedText,
    ResellerSiteConfigPayload,
    ResellerSiteConfigData,
    ResellerSiteConfigSnapshotData,
    ResellerBalanceData,
    ResellerLedgerData,
    ResellerWithdrawData,
    ResellerDashboardData,
    ResellerOrderListParams,
    ResellerOrderStatsParams,
    ResellerOrderData,
    ResellerOrderItemData,
    ResellerOrderDetailData,
    ResellerOrderStatsData,
    ResellerWithdrawApplyPayload,
    CreatePaymentPayload,
    PaymentCreateResult,
    CaptchaPayload,
} from './types'

// Re-export domain APIs
export { productAPI, postAPI, bannerAPI, categoryAPI, memberLevelAPI } from './product'
export { userAuthAPI, captchaAPI, configAPI } from './auth'
export { userProfileAPI } from './user'
export { userOrderAPI, guestOrderAPI, paymentAPI } from './order'
export { walletAPI, giftCardAPI } from './wallet'
export { affiliateAPI } from './affiliate'
export { resellerAPI } from './reseller'
export { apiCredentialAPI } from './credential'

// Default export for backward compatibility
export { default } from './client'
