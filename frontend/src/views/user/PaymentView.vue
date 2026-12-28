<template>
  <AppLayout>
    <div class="mx-auto max-w-4xl space-y-6">
      <div v-if="loading" class="flex items-center justify-center py-20">
        <div class="h-8 w-8 animate-spin rounded-full border-4 border-primary-500 border-t-transparent"></div>
      </div>
      <template v-else>
        <!-- Tab Switcher (hide during payment and subscription confirm) -->
        <div v-if="tabs.length > 1 && paymentPhase === 'select' && !selectedPlan" class="flex space-x-1 rounded-xl bg-gray-100 p-1 ring-2 ring-primary-500 ring-offset-2 ring-offset-white dark:bg-dark-800 dark:ring-offset-dark-900">
          <button v-for="tab in tabs" :key="tab.key" :disabled="submitting"
            class="flex-1 rounded-lg px-4 py-2.5 text-sm font-medium transition-colors duration-150"
            :class="activeTab === tab.key ? 'bg-primary-600 text-white shadow-sm dark:bg-primary-600 dark:text-white' : 'text-gray-600 hover:text-gray-800 dark:text-gray-300 dark:hover:text-white'"
            @click="activeTab = tab.key">{{ tab.label }}</button>
        </div>
        <!-- Payment in progress (shared by recharge and subscription) -->
        <template v-if="paymentPhase === 'paying'">
          <NativeUsdtCheckout
            v-if="nativeUsdtOrderId"
            :order-id="nativeUsdtOrderId"
            @updated="onNativeUsdtOrderUpdated"
          />
          <PaymentStatusPanel
            v-else
            :order-id="paymentState.orderId"
            :amount="paymentState.amount"
            :pay-amount="paymentState.payAmount"
            :qr-code="paymentState.qrCode"
            :expires-at="paymentState.expiresAt"
            :payment-type="paymentState.paymentType"
            :pay-url="paymentState.payUrl"
            :order-type="paymentState.orderType"
            :currency="paymentState.currency || selectedCurrency"
            :out-trade-no="paymentState.outTradeNo"
            :mobile-alipay-deep-link="paymentState.alipayMobilePrecreateDeepLink"
            @done="onPaymentDone"
            @success="onPaymentSuccess"
            @settled="onPaymentSettled"
          />
          <div v-if="nativeUsdtOrderId" class="flex flex-wrap gap-3">
            <button type="button" class="btn btn-secondary min-h-11" @click="leaveNativeUsdtCheckout">{{ t('payment.result.backToRecharge') }}</button>
            <button type="button" class="btn btn-secondary min-h-11" @click="router.push('/orders')">{{ t('payment.result.viewOrders') }}</button>
            <button v-if="nativeUsdtCompleted" type="button" class="btn btn-primary min-h-11" @click="openNativeUsdtResult">{{ t('payment.nativeUsdt.viewResult') }}</button>
          </div>
        </template>
        <!-- Tab content (select phase) -->
        <template v-else>
          <!-- Neither top-up nor subscriptions available (balance recharge disabled via API while subscriptions are off) -->
          <div v-if="tabs.length === 0" class="card py-16 text-center">
            <p class="text-gray-500 dark:text-gray-400">{{ t('payment.billingUnavailable') }}</p>
          </div>
          <!-- Top-up Tab -->
          <template v-else-if="activeTab === 'external'">
            <div class="card overflow-hidden p-0" data-testid="external-card-shop">
              <div class="flex flex-wrap items-center justify-between gap-3 border-b border-gray-200 px-5 py-4 dark:border-dark-700">
                <div>
                  <h2 class="text-base font-semibold text-gray-900 dark:text-white">{{ externalCardPurchaseName }}</h2>
                  <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ externalCardPurchaseDescription }}</p>
                </div>
                <div class="flex shrink-0 flex-wrap gap-2">
                  <button type="button" @click="router.push('/redeem')" data-testid="external-card-shop-redeem" class="btn btn-primary">{{ t('payment.externalCardPurchase.openRedeem') }}</button>
                  <a
                    :href="externalCardPurchaseUrl"
                    target="_blank"
                    rel="noopener noreferrer"
                    referrerpolicy="no-referrer"
                    data-testid="external-card-shop-new-window"
                    class="btn btn-secondary shrink-0"
                  >{{ t('payment.externalCardPurchase.openNewWindow') }}</a>
                </div>
              </div>
              <div v-if="externalCardFrameFailed" class="p-6 text-sm text-gray-600 dark:text-gray-300">
                {{ t('payment.externalCardPurchase.embedFailed') }}
              </div>
              <iframe
                v-else-if="externalCardPurchaseShowsEmbed"
                :src="externalCardPurchaseUrl"
                :title="externalCardPurchaseName"
                referrerpolicy="no-referrer"
                data-testid="external-card-shop-frame"
                class="h-[min(72vh,720px)] w-full border-0"
                @error="externalCardFrameFailed = true"
              ></iframe>
            </div>
          </template>
          <template v-else-if="activeTab === 'recharge'">
            <!-- Recharge Account Card -->
            <div class="card p-5">
              <p class="text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('payment.rechargeAccount') }}</p>
              <p class="mt-1 text-base font-semibold text-gray-900 dark:text-white">{{ user?.username || '' }}</p>
              <p class="mt-0.5 text-sm font-medium text-green-600 dark:text-green-400">{{ t('payment.currentBalance') }}: {{ user?.balance?.toFixed(2) || '0.00' }}</p>
            </div>
            <div v-if="enabledMethods.length === 0" class="card py-16 text-center">
              <p class="text-gray-500 dark:text-gray-400">{{ t('payment.notAvailable') }}</p>
            </div>
            <template v-else>
            <div class="card p-6">
              <!-- 充值赠送活动文案（后台 Markdown 配置，空则不渲染） -->
              <div
                v-if="renderedBonusNotice && !isNativeUsdt"
                class="mb-5 rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm leading-relaxed text-amber-900 dark:border-amber-500/30 dark:bg-amber-500/10 dark:text-amber-100 [&_a]:font-medium [&_a]:underline [&_h1]:text-base [&_h1]:font-semibold [&_h2]:text-base [&_h2]:font-semibold [&_h3]:text-sm [&_h3]:font-semibold [&_ol]:my-1 [&_ol]:ml-5 [&_ol]:list-decimal [&_p]:my-1 [&_strong]:font-semibold [&_ul]:my-1 [&_ul]:ml-5 [&_ul]:list-disc"
                data-testid="recharge-bonus-notice"
                v-html="renderedBonusNotice"
              ></div>
              <AmountInput
                v-model="amount"
                :amounts="[10, 20, 50, 100, 200, 500, 1000, 2000, 5000]"
                :min="globalMinAmount"
                :max="globalMaxAmount"
                :bonus-tiers="rechargeBonusTiers"
                :bonus-mode="rechargeBonusMode"
                :multiplier="balanceRechargeMultiplier"
                :currency="selectedCurrency"
              />
              <p v-if="amountError" class="mt-2 text-xs text-amber-600 dark:text-amber-300" role="alert">{{ amountError }}</p>
            </div>
            <div v-if="enabledMethods.length >= 1" class="card p-6">
              <PaymentMethodSelector
                :methods="methodOptions"
                :selected="selectedMethod"
                :disabled="submitting"
                @select="selectedMethod = $event"
              />
              <div v-if="isNativeUsdt" class="mt-4 border-t border-gray-200 pt-4 dark:border-dark-700" data-testid="native-usdt-network-select">
                <label for="native-usdt-network" class="input-label">{{ t('payment.nativeUsdt.chooseNetwork') }}</label>
                <select id="native-usdt-network" v-model="selectedNativeUsdtNetwork" class="input mt-1 min-h-11 w-full" :disabled="nativeUsdtNetworks.length === 0 || submitting">
                  <option value="" disabled>{{ t('payment.nativeUsdt.chooseNetwork') }}</option>
                  <option v-for="network in nativeUsdtNetworks" :key="network.key" :value="network.key">{{ network.display_name }}</option>
                </select>
                <p class="mt-2 text-xs text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.networkSelectionHint') }}</p>
              </div>
            </div>
            <div v-if="validAmount > 0" class="card p-6">
              <div class="space-y-2 text-sm">
                <div class="flex justify-between">
                  <span class="text-gray-500 dark:text-gray-400">{{ t('payment.paymentAmount') }}</span>
                  <span :class="discountAmount > 0 ? 'text-gray-500 line-through dark:text-gray-400' : 'text-gray-900 dark:text-white'">{{ formatSelectedPaymentAmount(validAmount) }}</span>
                </div>
                <div v-if="discountAmount > 0" class="flex justify-between" data-testid="recharge-discount-row">
                  <span class="text-gray-500 dark:text-gray-400">{{ t('payment.rechargeBonus.discountLabelWithPercent', { percent: formatRechargeBonusNumber(bonusQuote.percent) }) }}</span>
                  <span class="font-medium text-red-600 dark:text-red-400">-{{ formatSelectedPaymentAmount(discountAmount) }}</span>
                </div>
                <div v-if="feeRate > 0 && !isNativeUsdt" class="flex justify-between">
                  <span class="text-gray-500 dark:text-gray-400">{{ t('payment.fee') }} ({{ feeRate }}%)</span>
                  <span class="text-gray-900 dark:text-white">{{ formatSelectedPaymentAmount(feeAmount) }}</span>
                </div>
                <div v-if="showActualPay" class="flex justify-between border-t border-gray-200 pt-2 dark:border-dark-600">
                  <span class="font-medium text-gray-700 dark:text-gray-300">{{ t('payment.actualPay') }}</span>
                  <span class="text-lg font-semibold text-primary-700 dark:text-primary-400">{{ formatSelectedPaymentAmount(totalAmount) }}</span>
                </div>
                <div v-if="showBonusRow" class="flex justify-between" :class="{ 'border-t border-gray-200 pt-2 dark:border-dark-600': !showActualPay }" data-testid="recharge-bonus-row">
                  <span class="text-gray-500 dark:text-gray-400">{{ t('payment.rechargeBonus.amountLabelWithPercent', { percent: formatRechargeBonusNumber(bonusQuote.percent) }) }}</span>
                  <span class="font-medium text-red-600 dark:text-red-400">+${{ bonusQuote.bonus.toFixed(2) }}</span>
                </div>
                <div v-if="showCreditedBalance" class="flex justify-between" :class="{ 'border-t border-gray-200 pt-2 dark:border-dark-600': !showActualPay && !showBonusRow }" data-testid="recharge-credited-row">
                  <span class="text-gray-500 dark:text-gray-400">{{ t(isNativeUsdt ? 'payment.nativeUsdt.creditAmount' : 'payment.creditedBalance') }}</span>
                  <span :class="bonusQuote.percent > 0 ? 'font-semibold text-gray-900 dark:text-white' : 'text-gray-900 dark:text-white'">${{ creditedAmount.toFixed(2) }}</span>
                </div>
                <p v-if="balanceRechargeMultiplier !== 1" class="border-t border-gray-200 pt-2 text-xs text-gray-500 dark:border-dark-600 dark:text-gray-400">
                  {{ t('payment.rechargeRatePreview', { currency: selectedCurrency, usd: formatBalanceRechargeMultiplier(balanceRechargeMultiplier) }) }}
                </p>
              </div>
            </div>
            <section v-if="showNativeUsdtQuote" class="card p-5 sm:p-6" aria-labelledby="native-usdt-quote-title" data-testid="native-usdt-quote">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <h2 id="native-usdt-quote-title" class="text-sm font-semibold text-gray-900 dark:text-white">{{ t('payment.nativeUsdt.quotePreview') }}</h2>
                <button type="button" class="btn btn-secondary min-h-11" :disabled="nativeUsdtQuoteLoading || submitting" data-testid="native-usdt-quote-refresh" @click="nativeUsdtQuoteRevision++">
                  {{ t('payment.nativeUsdt.quoteRefresh') }}
                </button>
              </div>
              <div aria-live="polite" class="mt-2">
                <template v-if="nativeUsdtQuote">
                  <p class="font-medium tabular-nums text-gray-900 dark:text-white" data-testid="native-usdt-quote-rate">{{ t('payment.nativeUsdt.quoteRate', { rate: nativeUsdtQuoteRate }) }}</p>
                  <p class="mt-1 text-xs text-gray-500 dark:text-gray-400" data-testid="native-usdt-quote-source">
                    {{ t('payment.nativeUsdt.quoteSourceAndTime', { source: nativeUsdtQuoteSource, time: formatDateTime(nativeUsdtQuote.fetched_at, undefined, localeCode) }) }}
                  </p>
                  <dl v-if="nativeUsdtQuote.pay_cny && nativeUsdtQuote.base_usdt" class="mt-3 space-y-2 border-t border-gray-200 pt-3 text-sm dark:border-dark-600">
                    <div class="flex flex-wrap justify-between gap-x-4 gap-y-1">
                      <dt class="text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.quotePayCny') }}</dt>
                      <dd class="tabular-nums text-gray-900 dark:text-white" data-testid="native-usdt-quote-pay-cny">{{ t('payment.nativeUsdt.quoteCnyValue', { amount: nativeUsdtQuote.pay_cny }) }}</dd>
                    </div>
                    <div class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
                      <dt class="font-medium text-gray-700 dark:text-gray-300">{{ t('payment.nativeUsdt.quoteBaseUsdt') }}</dt>
                      <dd class="text-lg font-semibold tabular-nums text-primary-700 dark:text-primary-400" data-testid="native-usdt-quote-base">{{ nativeUsdtQuote.base_usdt }} USDT</dd>
                    </div>
                  </dl>
                </template>
                <template v-else>
                  <p v-if="nativeUsdtQuoteIssue" class="text-sm text-amber-700 dark:text-amber-300">{{ t(nativeUsdtQuoteIssue) }}</p>
                  <p v-if="nativeUsdtQuoteLoading" class="text-sm text-gray-500 dark:text-gray-400">{{ t('payment.nativeUsdt.quoteLoading') }}</p>
                </template>
              </div>
              <p class="mt-3 text-xs leading-relaxed text-gray-500 dark:text-gray-400">
                {{ t('payment.nativeUsdt.quoteBasis') }}
                <span v-if="nativeUsdtMaxTail">{{ t('payment.nativeUsdt.quoteTail', { max: nativeUsdtMaxTail }) }}</span>
              </p>
            </section>
            <p v-if="isNativeUsdt && errorMessage" class="text-sm text-red-700 dark:text-red-300" role="alert">{{ errorMessage }}</p>
            <button :class="['btn w-full py-3 text-base font-medium', paymentButtonClass]" :disabled="!canSubmit || submitting" @click="handleSubmitRecharge">
              <span v-if="submitting" class="flex items-center justify-center gap-2">
                <span class="h-4 w-4 animate-spin rounded-full border-2 border-white border-t-transparent"></span>
                {{ t('common.processing') }}
              </span>
              <span v-else-if="isNativeUsdt">{{ t('payment.nativeUsdt.createOrder') }}</span>
              <span v-else>{{ t('payment.createOrder') }} {{ formatSelectedPaymentAmount(totalAmount) }}</span>
            </button>
            </template>
          </template>
          <!-- Subscribe Tab -->
          <template v-else-if="activeTab === 'subscription'">
            <!-- Subscription confirm (inline, replaces plan list) -->
            <template v-if="selectedPlan">
              <div class="card p-5">
                <!-- Header: platform badge + plan name -->
                <div class="mb-3 flex flex-wrap items-center gap-2">
                  <span :class="['rounded-md border px-2 py-0.5 text-xs font-medium', planBadgeClass]">
                    {{ platformLabel(selectedPlan.group_platform || '') }}
                  </span>
                  <h3 class="text-lg font-semibold text-gray-900 dark:text-white">{{ selectedPlan.name }}</h3>
                </div>
                <!-- Price -->
                <div class="flex items-baseline gap-2">
                  <span v-if="selectedPlan.original_price" class="text-sm text-gray-500 line-through dark:text-gray-400">
                    {{ formatSelectedSubscriptionPaymentAmount(selectedPlan.original_price) }}
                  </span>
                  <span :class="['text-3xl font-semibold', planTextClass]">{{ formatSelectedSubscriptionPaymentAmount(selectedPlan.price) }}</span>
                  <span class="text-sm text-gray-500 dark:text-gray-400">/ {{ planValiditySuffix }}</span>
                </div>
                <!-- Description -->
                <p v-if="selectedPlan.description" class="mt-2 text-sm leading-relaxed text-gray-500 dark:text-gray-400">
                  {{ selectedPlan.description }}
                </p>
                <!-- Rate + Limits grid -->
                <div class="mt-3 grid grid-cols-2 gap-3">
                  <div>
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.rate') }}</span>
                    <div class="flex items-baseline">
                      <span :class="['text-lg font-semibold', planTextClass]">×{{ selectedPlan.rate_multiplier ?? 1 }}</span>
                    </div>
                  </div>
                  <div v-if="planHasPeakRate(selectedPlan)">
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.peakRate') }}</span>
                    <div class="text-sm font-semibold text-amber-700 dark:text-amber-300">
                      {{ planPeakRateLabel(selectedPlan) }}
                    </div>
                  </div>
                  <div v-if="selectedPlan.daily_limit_usd != null">
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.dailyLimit') }}</span>
                    <div class="text-lg font-semibold text-gray-800 dark:text-gray-200">${{ selectedPlan.daily_limit_usd }}</div>
                  </div>
                  <div v-if="selectedPlan.weekly_limit_usd != null">
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.weeklyLimit') }}</span>
                    <div class="text-lg font-semibold text-gray-800 dark:text-gray-200">${{ selectedPlan.weekly_limit_usd }}</div>
                  </div>
                  <div v-if="selectedPlan.monthly_limit_usd != null">
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.monthlyLimit') }}</span>
                    <div class="text-lg font-semibold text-gray-800 dark:text-gray-200">${{ selectedPlan.monthly_limit_usd }}</div>
                  </div>
                  <div v-if="selectedPlan.daily_limit_usd == null && selectedPlan.weekly_limit_usd == null && selectedPlan.monthly_limit_usd == null">
                    <span class="text-xs text-gray-500 dark:text-gray-400">{{ t('payment.planCard.quota') }}</span>
                    <div class="text-lg font-semibold text-gray-800 dark:text-gray-200">{{ t('payment.planCard.unlimited') }}</div>
                  </div>
                </div>
              </div>
              <div v-if="enabledMethods.length >= 1" class="card p-6">
                <PaymentMethodSelector
                  :methods="subMethodOptions"
                  :selected="selectedMethod"
                  @select="selectedMethod = $event"
                />
              </div>
              <div v-if="feeRate > 0 && selectedPlan.price > 0" class="card p-6">
                <div class="space-y-2 text-sm">
                  <div class="flex justify-between">
                    <span class="text-gray-500 dark:text-gray-400">{{ t('payment.amountLabel') }}</span>
                    <span class="text-gray-900 dark:text-white">{{ formatSelectedPaymentAmount(subPaymentAmount) }}</span>
                  </div>
                  <div class="flex justify-between">
                    <span class="text-gray-500 dark:text-gray-400">{{ t('payment.fee') }} ({{ feeRate }}%)</span>
                    <span class="text-gray-900 dark:text-white">{{ formatSelectedPaymentAmount(subFeeAmount) }}</span>
                  </div>
                  <div class="flex justify-between border-t border-gray-200 pt-2 dark:border-dark-600">
                    <span class="font-medium text-gray-700 dark:text-gray-300">{{ t('payment.actualPay') }}</span>
                    <span class="text-lg font-semibold text-primary-700 dark:text-primary-400">{{ formatSelectedPaymentAmount(subTotalAmount) }}</span>
                  </div>
                </div>
              </div>
              <button :class="['btn w-full py-3 text-base font-medium', paymentButtonClass]" :disabled="!canSubmitSubscription || submitting" @click="confirmSubscribe">
                <span v-if="submitting" class="flex items-center justify-center gap-2">
                  <span class="h-4 w-4 animate-spin rounded-full border-2 border-white border-t-transparent"></span>
                  {{ t('common.processing') }}
                </span>
                <span v-else>{{ t('payment.createOrder') }} {{ formatSelectedPaymentAmount(subTotalAmount) }}</span>
              </button>
              <button class="btn btn-secondary w-full" @click="selectedPlan = null">{{ t('common.cancel') }}</button>
            </template>
            <!-- Plan list -->
            <template v-else>
              <div v-if="checkout.plans.length === 0" class="card py-16 text-center">
                <Icon name="gift" size="xl" class="mx-auto mb-3 text-gray-300 dark:text-dark-600" />
                <p class="text-gray-500 dark:text-gray-400">{{ t('payment.noPlans') }}</p>
              </div>
              <div v-else :class="planGridClass">
                <SubscriptionPlanCard v-for="plan in checkout.plans" :key="plan.id" :plan="plan" :active-subscriptions="activeSubscriptions" @select="selectPlan" />
              </div>
              <!-- Active subscriptions (compact, below plan list) -->
              <div v-if="activeSubscriptions.length > 0">
                <p class="mb-2 text-xs font-medium text-gray-500 dark:text-gray-400">{{ t('payment.activeSubscription') }}</p>
                <div class="space-y-2">
                  <div v-for="sub in activeSubscriptions" :key="sub.id"
                    class="flex items-center gap-3 rounded-xl border border-gray-100 bg-white px-3 py-2 dark:border-dark-700 dark:bg-dark-800">
                    <div :class="['h-6 w-1 shrink-0 rounded-full', platformAccentBarClass(sub.group?.platform || '')]" />
                    <div class="min-w-0 flex-1">
                      <div class="flex items-center gap-1.5">
                        <span class="truncate text-xs font-semibold text-gray-900 dark:text-white">{{ sub.group?.name || t('payment.groupFallback', { id: sub.group_id }) }}</span>
                        <span :class="['shrink-0 rounded-full px-1.5 py-0.5 text-[9px] font-medium', platformBadgeLightClass(sub.group?.platform || '')]">{{ platformLabel(sub.group?.platform || '') }}</span>
                      </div>
                      <div class="flex flex-wrap gap-x-3 text-[11px] text-gray-500 dark:text-gray-400">
                        <span>{{ t('payment.planCard.rate') }}: ×{{ sub.group?.rate_multiplier ?? 1 }}</span>
                        <span v-if="subscriptionHasPeakRate(sub)">{{ t('payment.planCard.peakRate') }}: {{ subscriptionPeakRateLabel(sub) }}</span>
                        <span v-if="sub.group?.daily_limit_usd == null && sub.group?.weekly_limit_usd == null && sub.group?.monthly_limit_usd == null">{{ t('payment.planCard.quota') }}: {{ t('payment.planCard.unlimited') }}</span>
                        <span v-if="sub.expires_at">{{ t('userSubscriptions.daysRemaining', { days: getDaysRemaining(sub.expires_at) }) }}</span>
                        <span v-else>{{ t('userSubscriptions.noExpiration') }}</span>
                      </div>
                    </div>
                    <span class="badge badge-success shrink-0 text-[10px]">{{ t('userSubscriptions.status.active') }}</span>
                  </div>
                </div>
              </div>
            </template>
          </template>
        </template>
        <div v-if="(checkout.help_text || checkout.help_image_url) && paymentPhase === 'select' && !selectedPlan" class="card p-4">
          <div class="flex flex-col items-center gap-3">
            <img v-if="checkout.help_image_url" :src="checkout.help_image_url" alt=""
              class="h-40 max-w-full cursor-pointer rounded-lg object-contain transition-opacity hover:opacity-80"
              @click="previewImage = checkout.help_image_url" />
            <div v-if="checkout.help_text" class="markdown-body w-full overflow-x-auto break-words" v-html="renderedHelpText"></div>
          </div>
        </div>
      </template>
    </div>
    <!-- Renewal Plan Selection Modal -->
    <Teleport to="body">
      <Transition name="modal">
        <div v-if="showRenewalModal" class="fixed inset-0 z-50 flex items-center justify-center bg-black/60 backdrop-blur-sm p-4" @click.self="closeRenewalModal">
          <div class="relative flex max-h-full w-full max-w-lg flex-col rounded-2xl border border-gray-200 bg-white p-6 shadow-pop dark:border-dark-700 dark:bg-dark-800">
            <!-- Close button -->
            <button class="absolute right-4 top-4 rounded-lg p-1 text-gray-500 transition-colors hover:bg-gray-100 hover:text-gray-600 dark:hover:bg-dark-700 dark:hover:text-gray-200" @click="closeRenewalModal">
              <svg class="h-5 w-5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2"><path stroke-linecap="round" stroke-linejoin="round" d="M6 18L18 6M6 6l12 12" /></svg>
            </button>
            <h3 class="mb-4 shrink-0 text-lg font-semibold text-gray-900 dark:text-white">{{ t('payment.selectPlan') }}</h3>
            <div class="min-h-0 space-y-4 overflow-y-auto">
              <SubscriptionPlanCard v-for="plan in renewalPlans" :key="plan.id" :plan="plan" :active-subscriptions="activeSubscriptions" @select="selectPlanFromModal" />
            </div>
          </div>
        </div>
      </Transition>
    </Teleport>
    <!-- Image Preview Overlay -->
    <Teleport to="body">
      <Transition name="modal">
        <div v-if="previewImage" class="fixed inset-0 z-[60] flex items-center justify-center bg-black/70 backdrop-blur-sm" @click="previewImage = ''">
          <img :src="previewImage" alt="" class="max-h-[85vh] max-w-[90vw] rounded-xl object-contain shadow-pop" />
        </div>
      </Transition>
    </Teleport>
  </AppLayout>
</template>

<script setup lang="ts">
import { ref, computed, onMounted, onBeforeUnmount, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { marked } from 'marked'
import DOMPurify from 'dompurify'
import '@/styles/announcement-markdown.css'
import { useRoute, useRouter } from 'vue-router'
import { useAuthStore } from '@/stores/auth'
import { usePaymentStore } from '@/stores/payment'
import { useSubscriptionStore } from '@/stores/subscriptions'
import { useAppStore } from '@/stores'
import { FeatureFlags, resolveFeatureFlag } from '@/utils/featureFlags'
import { paymentAPI } from '@/api/payment'
import { extractApiErrorCode, extractApiErrorMessage, extractApiErrorMetadata, extractI18nErrorMessage } from '@/utils/apiError'
import { isMobileDevice } from '@/utils/device'
import { formatDateTime } from '@/utils/format'
import { hasPeakRate, formatPeakRateWindow, serverTimezoneLabel, type PeakRateFields } from '@/utils/peak-rate'
import { buildExternalCardPurchaseUrl, externalCardPurchaseDisplayName, normalizeExternalCardPurchaseDisplayMode } from '@/utils/externalCardPurchase'
import type { SubscriptionPlan, CheckoutInfoResponse, CreateOrderResult, OrderType, PaymentOrder } from '@/types/payment'
import { formatBalanceRechargeMultiplier, formatRechargeBonusNumber, normalizeRechargeBonusMode, normalizeRechargeBonusTiers, quoteRechargeBonus } from '@/utils/rechargeBonus'
import AppLayout from '@/components/layout/AppLayout.vue'
import AmountInput from '@/components/payment/AmountInput.vue'
import PaymentMethodSelector from '@/components/payment/PaymentMethodSelector.vue'
import { METHOD_ORDER, getPaymentPopupFeatures, isBuiltInAlipayMethod, isBuiltInWxpayMethod } from '@/components/payment/providerConfig'
import {
  PAYMENT_RECOVERY_STORAGE_KEY,
  buildCreateOrderPayload,
  clearPaymentRecoverySnapshot,
  decidePaymentLaunch,
  getVisibleMethods,
  normalizeVisibleMethod,
  readPaymentRecoverySnapshot,
  type PaymentRecoverySnapshot,
  writePaymentRecoverySnapshot,
} from '@/components/payment/paymentFlow'
import { platformAccentBarClass, platformBadgeLightClass, platformBadgeClass, platformTextClass, platformLabel } from '@/utils/platformColors'
import SubscriptionPlanCard from '@/components/payment/SubscriptionPlanCard.vue'
import PaymentStatusPanel from '@/components/payment/PaymentStatusPanel.vue'
import NativeUsdtCheckout from '@/components/payment/NativeUsdtCheckout.vue'
import type { NativeUsdtNetwork, NativeUsdtQuotePreview } from '@/types/payment'
import Icon from '@/components/icons/Icon.vue'
import { DEFAULT_PAYMENT_CURRENCY, formatPaymentAmount, normalizePaymentCurrency } from '@/components/payment/currency'
import { planValiditySuffix as validitySuffixOf } from '@/components/payment/validity'
import type { PaymentMethodOption } from '@/components/payment/PaymentMethodSelector.vue'
import { buildPaymentErrorToastMessage, describePaymentScenarioError } from './paymentUx'
import { hasWechatResumeQuery, parseWechatResumeRoute, stripWechatResumeQuery } from './paymentWechatResume'

const i18n = useI18n()
const { t } = i18n
const route = useRoute()
const router = useRouter()
const authStore = useAuthStore()
const paymentStore = usePaymentStore()
const subscriptionStore = useSubscriptionStore()
const appStore = useAppStore()

const user = computed(() => authStore.user)
const activeSubscriptions = computed(() => subscriptionStore.activeSubscriptions)

function getDaysRemaining(expiresAt: string): number {
  const diff = new Date(expiresAt).getTime() - Date.now()
  return Math.max(0, Math.ceil(diff / (1000 * 60 * 60 * 24)))
}

function subscriptionHasPeakRate(sub: { group?: PeakRateFields | null }): boolean {
  return hasPeakRate(sub.group)
}

function subscriptionPeakRateLabel(sub: { group?: PeakRateFields | null }): string {
  return formatPeakRateWindow(sub.group, serverTimezoneLabel(appStore.cachedPublicSettings?.server_utc_offset))
}

const loading = ref(true)
const submitting = ref(false)
const errorMessage = ref('')
const errorHintMessage = ref('')
const activeTab = ref<'recharge' | 'subscription' | 'external'>('recharge')
const amount = ref<number | null>(null)
const selectedMethod = ref('')
const selectedNativeUsdtNetwork = ref('')
const nativeUsdtOrderId = ref(0)
const nativeUsdtCompleted = ref(false)
const nativeOrderStorageKey = computed(() => 'glorycode.native-usdt.active-order.' + (user.value?.id ?? 'current'))
const nativeNetworkStorageKey = computed(() => 'glorycode.native-usdt.network.' + (user.value?.id ?? 'current'))
const nativeAttemptStorageKey = computed(() => 'glorycode.native-usdt.attempt.' + (user.value?.id ?? 'current'))
let paymentViewDisposed = false
const isNativeUsdt = computed(() => selectedMethod.value === 'native_usdt')
const rejectedNativeUsdtAmount = ref<{ amount: number; message: string } | null>(null)
const selectedPlan = ref<SubscriptionPlan | null>(null)
const previewImage = ref('')
const externalCardFrameFailed = ref(false)
const paymentPhase = ref<'select' | 'paying'>('select')

interface CreateOrderOptions {
  openid?: string
  wechatResumeToken?: string
  paymentType?: string
  isResume?: boolean
  mobileQrFallbackAttempted?: boolean
}

interface WeixinJSBridgeLike {
  invoke(
    action: string,
    payload: Record<string, unknown>,
    callback: (result: Record<string, unknown>) => void,
  ): void
}

function emptyPaymentState(): PaymentRecoverySnapshot {
  return {
    orderId: 0,
    amount: 0,
    qrCode: '',
    expiresAt: '',
    paymentType: '',
    payUrl: '',
    outTradeNo: '',
    clientSecret: '',
    intentId: '',
    currency: '',
    countryCode: '',
    paymentEnv: '',
    payAmount: 0,
    orderType: '',
    paymentMode: '',
    resumeToken: '',
    alipayMobilePrecreateDeepLink: false,
    createdAt: 0,
  }
}

function getWeixinJSBridge(): WeixinJSBridgeLike | undefined {
  return (window as Window & { WeixinJSBridge?: WeixinJSBridgeLike }).WeixinJSBridge
}

function waitForWeixinJSBridge(timeoutMs = 4000): Promise<WeixinJSBridgeLike | null> {
  const existing = getWeixinJSBridge()
  if (existing) return Promise.resolve(existing)

  return new Promise((resolve) => {
    let settled = false
    const finish = (bridge: WeixinJSBridgeLike | null) => {
      if (settled) return
      settled = true
      document.removeEventListener('WeixinJSBridgeReady', handleReady)
      document.removeEventListener('onWeixinJSBridgeReady', handleReady)
      window.clearTimeout(timer)
      resolve(bridge)
    }
    const handleReady = () => finish(getWeixinJSBridge() ?? null)
    const timer = window.setTimeout(() => finish(getWeixinJSBridge() ?? null), timeoutMs)
    document.addEventListener('WeixinJSBridgeReady', handleReady, false)
    document.addEventListener('onWeixinJSBridgeReady', handleReady, false)
  })
}

async function invokeWechatJsapiPayment(payload: Record<string, unknown>): Promise<Record<string, unknown>> {
  const bridge = await waitForWeixinJSBridge()
  if (!bridge) {
    throw new Error('WECHAT_JSAPI_UNAVAILABLE')
  }
  return new Promise((resolve) => {
    bridge.invoke('getBrandWCPayRequest', payload, (result) => resolve(result || {}))
  })
}

const paymentState = ref<PaymentRecoverySnapshot>(emptyPaymentState())

function persistRecoverySnapshot(snapshot: PaymentRecoverySnapshot) {
  if (typeof window === 'undefined' || !snapshot.orderId) return
  writePaymentRecoverySnapshot(window.localStorage, snapshot, PAYMENT_RECOVERY_STORAGE_KEY)
}

function removeRecoverySnapshot() {
  if (typeof window === 'undefined') return
  clearPaymentRecoverySnapshot(window.localStorage, PAYMENT_RECOVERY_STORAGE_KEY)
}

function resetPayment() {
  paymentPhase.value = 'select'
  paymentState.value = emptyPaymentState()
  removeRecoverySnapshot()
}

async function redirectToPaymentResult(state: PaymentRecoverySnapshot): Promise<void> {
  const query: Record<string, string | undefined> = {}
  if (state.orderId > 0) {
    query.order_id = String(state.orderId)
  }
  if (state.outTradeNo) {
    query.out_trade_no = state.outTradeNo
  }
  if (state.resumeToken) {
    query.resume_token = state.resumeToken
  }
  await router.push({
    path: '/payment/result',
    query,
  })
}

function buildWechatOAuthAuthorizeUrl(
  authorizeUrl: string,
  context: { paymentType: string; orderType: OrderType; planId?: number; orderAmount: number },
): string {
  const normalizedUrl = authorizeUrl.trim()
  if (!normalizedUrl || typeof window === 'undefined') {
    return normalizedUrl
  }

  try {
    const targetUrl = new URL(normalizedUrl, window.location.origin)
    const redirectPath = targetUrl.searchParams.get('redirect') || '/purchase'
    const redirectUrl = new URL(redirectPath, window.location.origin)
    const paymentType = normalizeVisibleMethod(context.paymentType) || context.paymentType.trim() || 'wxpay'

    redirectUrl.searchParams.set('payment_type', paymentType)
    redirectUrl.searchParams.set('order_type', context.orderType)

    if (context.planId) {
      redirectUrl.searchParams.set('plan_id', String(context.planId))
    } else {
      redirectUrl.searchParams.delete('plan_id')
    }

    if (context.orderAmount > 0) {
      redirectUrl.searchParams.set('amount', String(context.orderAmount))
    } else {
      redirectUrl.searchParams.delete('amount')
    }

    targetUrl.searchParams.set('redirect', `${redirectUrl.pathname}${redirectUrl.search}`)
    return targetUrl.toString()
  } catch {
    return normalizedUrl
  }
}

function onPaymentDone() {
  const wasSubscription = paymentState.value.orderType === 'subscription'
  resetPayment()
  selectedPlan.value = null
  if (wasSubscription) {
    subscriptionStore.fetchActiveSubscriptions(true).catch(() => {})
  }
}

async function onPaymentSuccess() {
  const completedPayment = { ...paymentState.value }
  removeRecoverySnapshot()
  authStore.refreshUser()
  if (paymentState.value.orderType === 'subscription') {
    subscriptionStore.fetchActiveSubscriptions(true).catch(() => {})
  }
  await redirectToPaymentResult(completedPayment)
}

function onPaymentSettled() {
  removeRecoverySnapshot()
}

// All checkout data from single API call
const checkout = ref<CheckoutInfoResponse>({
  methods: {}, global_min: 0, global_max: 0,
  plans: [], balance_disabled: false, balance_recharge_multiplier: 1, subscription_usd_to_cny_rate: 0, recharge_fee_rate: 0, help_text: '', help_image_url: '', stripe_publishable_key: '',
  recharge_bonus_tiers: [], recharge_bonus_mode: 'bonus', recharge_bonus_notice: '',
})

const renderedHelpText = computed(() => DOMPurify.sanitize(
  marked.parse(checkout.value.help_text || '', { async: false, gfm: true, breaks: false }),
))

// 充值赠送活动文案：后台 Markdown 配置，空字符串时金额卡顶部不渲染
const renderedBonusNotice = computed(() => {
  const raw = (checkout.value.recharge_bonus_notice || '').trim()
  if (!raw) return ''
  return DOMPurify.sanitize(marked.parse(raw, { async: false, gfm: true, breaks: true }))
})

// 订阅功能开关（public settings 的 subscription_enabled，opt-out）。关闭后购买页只保留充值：
// 不再渲染「订阅」tab，只剩单个 tab 时顶部切换器也随之隐藏。
const subscriptionEnabled = computed(() => resolveFeatureFlag(appStore.cachedPublicSettings, FeatureFlags.subscription))
const externalCardPurchaseEnabled = computed(() => appStore.cachedPublicSettings?.external_card_purchase_enabled === true)
const externalCardPurchaseUrl = computed(() => buildExternalCardPurchaseUrl(appStore.cachedPublicSettings?.external_card_purchase_url))
const externalCardPurchaseName = computed(() => externalCardPurchaseDisplayName(appStore.cachedPublicSettings?.external_card_purchase_name, t('payment.externalCardPurchase.title')))
const externalCardPurchaseDescription = computed(() => externalCardPurchaseDisplayName(appStore.cachedPublicSettings?.external_card_purchase_description, t('payment.externalCardPurchase.redeemHint')))
const externalCardPurchaseShowsEmbed = computed(() => normalizeExternalCardPurchaseDisplayMode(appStore.cachedPublicSettings?.external_card_purchase_display_mode) !== 'new_window')
const internalPaymentEnabled = computed(() => appStore.cachedPublicSettings?.payment_enabled !== false)

const tabs = computed(() => {
  const result: { key: 'recharge' | 'subscription' | 'external'; label: string }[] = []
  if (internalPaymentEnabled.value && !checkout.value.balance_disabled) result.push({ key: 'recharge', label: t('payment.tabTopUp') })
  if (internalPaymentEnabled.value && subscriptionEnabled.value) result.push({ key: 'subscription', label: t('payment.tabSubscribe') })
  if (externalCardPurchaseEnabled.value && externalCardPurchaseUrl.value) result.push({ key: 'external', label: t('payment.tabExternalCard') })
  return result
})

// tab 列表随 checkout（balance_disabled）与订阅开关变化。当前 tab 不在列表里时收敛到第一个可用 tab，
// 两个方向都覆盖：关闭订阅 → 回到充值；仅订阅站点重新打开订阅 → 进入订阅。列表为空时模板展示不可用提示。
watch(tabs, (available) => {
  if (available.some((tab) => tab.key === activeTab.value)) return
  const leavingSubscription = activeTab.value === 'subscription'
  activeTab.value = available[0]?.key ?? 'recharge'
  if (leavingSubscription) selectedPlan.value = null
}, { immediate: true })

const visibleMethods = computed(() => {
  const methods = getVisibleMethods(checkout.value.methods)
  delete methods.epusdt
  if (checkout.value.native_usdt_enabled !== true || nativeUsdtNetworks.value.length === 0) delete methods.native_usdt
  return methods
})
const nativeUsdtNetworks = computed<NativeUsdtNetwork[]>(() => checkout.value.native_usdt_enabled ? (checkout.value.native_usdt_networks ?? []) : [])
watch(selectedMethod, (next, previous) => {
  if (next === 'native_usdt' || previous === 'native_usdt') errorMessage.value = ''
})
watch(selectedNativeUsdtNetwork, network => {
  if (network && nativeUsdtNetworks.value.some(item => item.key === network)) {
    localStorage.setItem(nativeNetworkStorageKey.value, network)
  }
})
const enabledMethods = computed(() => Object.keys(visibleMethods.value))
const validAmount = computed(() => amount.value ?? 0)
const balanceRechargeMultiplier = computed(() => {
  if (isNativeUsdt.value) {
    const nativeMultiplier = checkout.value.native_usdt_balance_multiplier ?? 1
    return Number.isFinite(nativeMultiplier) && nativeMultiplier > 0 ? nativeMultiplier : 1
  }
  const multiplier = checkout.value.balance_recharge_multiplier
  return Number.isFinite(multiplier) && multiplier > 0 ? multiplier : 1
})
// 订阅 CNY 换算汇率（1 USD = X CNY）。0 = 未配置，订阅保持 price 直付（与后端 opt-in 条件严格镜像）。
const subscriptionUsdToCnyRate = computed(() => {
  const rate = checkout.value.subscription_usd_to_cny_rate
  return Number.isFinite(rate) && rate > 0 ? rate : 0
})
const rechargeBonusTiers = computed(() => isNativeUsdt.value ? [] : normalizeRechargeBonusTiers(checkout.value.recharge_bonus_tiers))
const rechargeBonusMode = computed(() => normalizeRechargeBonusMode(checkout.value.recharge_bonus_mode))

// Adaptive grid: center single card, 2-col for 2 plans, 3-col for 3+
const planGridClass = computed(() => {
  const n = checkout.value.plans.length
  if (n <= 2) return 'grid grid-cols-1 gap-5 sm:grid-cols-2'
  return 'grid grid-cols-1 gap-5 sm:grid-cols-2 lg:grid-cols-3'
})

// Check if an amount fits a method's [min, max]. 0 = no limit.
function amountFitsMethod(amt: number, methodType: string): boolean {
  if (amt <= 0) return true
  const ml = visibleMethods.value[methodType]
  if (!ml) return false
  if (ml.single_min > 0 && amt < ml.single_min) return false
  if (ml.single_max > 0 && amt > ml.single_max) return false
  return true
}

// Visible methods decide the amount range shown to users.
const globalMinAmount = computed(() => {
  if (isNativeUsdt.value) return selectedLimit.value?.single_min ?? 0
  const limits = Object.values(visibleMethods.value)
  if (limits.length === 0) return 0
  if (limits.some(limit => limit.single_min <= 0)) return 0
  return Math.min(...limits.map(limit => limit.single_min))
})
const globalMaxAmount = computed(() => {
  if (isNativeUsdt.value) return selectedLimit.value?.single_max ?? 0
  const limits = Object.values(visibleMethods.value)
  if (limits.length === 0) return 0
  if (limits.some(limit => limit.single_max <= 0)) return 0
  return Math.max(...limits.map(limit => limit.single_max))
})

// Selected method's limits (for validation and error messages)
const selectedLimit = computed(() => visibleMethods.value[selectedMethod.value])
const selectedCurrency = computed(() => normalizePaymentCurrency(selectedLimit.value?.currency))
const localeCode = computed(() => {
  const raw = i18n.locale as unknown
  if (typeof raw === 'string') return raw
  if (raw && typeof raw === 'object' && 'value' in raw) {
    return String((raw as { value?: string }).value || '')
  }
  return undefined
})

function currencyFractionDigits(currency: string): number {
  try {
    return new Intl.NumberFormat(undefined, {
      style: 'currency',
      currency,
    }).resolvedOptions().maximumFractionDigits ?? 2
  } catch {
    return 2
  }
}

function roundPaymentAmount(value: number, currency: string): number {
  if (!Number.isFinite(value)) return 0
  const factor = 10 ** currencyFractionDigits(currency)
  return Math.round(value * factor) / factor
}

function ceilPaymentAmount(value: number, currency: string): number {
  if (!Number.isFinite(value)) return 0
  const factor = 10 ** currencyFractionDigits(currency)
  return Math.ceil(value * factor) / factor
}

function subscriptionPaymentAmountForCurrency(value: number, currency: string): number {
  const rate = subscriptionUsdToCnyRate.value
  if (rate <= 0 || currency !== DEFAULT_PAYMENT_CURRENCY) return roundPaymentAmount(value, currency)
  return roundPaymentAmount(value * rate, currency)
}

function formatSelectedPaymentAmount(value: number): string {
  return formatPaymentAmount(value, selectedCurrency.value, localeCode.value)
}

function formatSelectedSubscriptionPaymentAmount(value: number): string {
  return formatSelectedPaymentAmount(subscriptionPaymentAmountForCurrency(value, selectedCurrency.value))
}

// 充值优惠：阈值按输入金额命中；赠金模式按到账基数（输入 × 倍率）加赠送，折扣模式按百分比减实付。
// 与后端 quoteRechargeBonus 一致；渠道限额、手续费、实付都按折后基数（payBaseAmount）计算，提交仍发送输入金额。
const bonusQuote = computed(() => quoteRechargeBonus(rechargeBonusTiers.value, validAmount.value, {
  multiplier: balanceRechargeMultiplier.value,
  mode: rechargeBonusMode.value,
  currencyDigits: currencyFractionDigits(selectedCurrency.value),
}))
const payBaseAmount = computed(() => bonusQuote.value.payBase)
const discountAmount = computed(() => roundPaymentAmount(validAmount.value - payBaseAmount.value, selectedCurrency.value))
const creditedAmount = computed(() => bonusQuote.value.credited)
const showBonusRow = computed(() => bonusQuote.value.mode !== 'discount' && bonusQuote.value.bonus > 0)
const showCreditedBalance = computed(() => isNativeUsdt.value || balanceRechargeMultiplier.value !== 1 || bonusQuote.value.percent > 0)

const methodOptions = computed<PaymentMethodOption[]>(() =>
  enabledMethods.value.map((type) => {
    const ml = visibleMethods.value[type]
    return {
      type,
      display_name: ml?.display_name,
      fee_rate: ml?.fee_rate ?? 0,
      available: ml?.available !== false && amountFitsMethod(payBaseAmount.value, type),
    }
  })
)

const feeRate = computed(() => {
  if (isNativeUsdt.value) return selectedLimit.value?.fee_rate ?? 0
  return checkout.value.recharge_fee_rate ?? 0
})
const feeAmount = computed(() =>
  feeRate.value > 0 && payBaseAmount.value > 0
    ? Math.ceil(((payBaseAmount.value * feeRate.value) / 100) * 100) / 100
    : 0
)
const totalAmount = computed(() =>
  feeRate.value > 0 && payBaseAmount.value > 0
    ? Math.round((payBaseAmount.value + feeAmount.value) * 100) / 100
    : payBaseAmount.value
)
const showActualPay = computed(() => !isNativeUsdt.value && (feeRate.value > 0 || discountAmount.value > 0))

const nativeUsdtAmountError = computed(() => {
  const rejected = rejectedNativeUsdtAmount.value
  return isNativeUsdt.value && rejected?.amount === validAmount.value ? rejected.message : ''
})

function nativeUsdtInvalidAmountMessage(amount: number, error: unknown): string {
  const limits = extractApiErrorMetadata(error)
  if (limits?.min_usdt) return t('payment.nativeUsdt.usdtAmountTooLow', { min: limits.min_usdt })
  const minimum = Number(limits?.min)
  const maximum = Number(limits?.max)
  if (minimum > 0 && amount < minimum) {
    return t('payment.amountTooLow', { min: formatSelectedPaymentAmount(minimum) })
  }
  if (maximum > 0 && amount > maximum) {
    return t('payment.amountTooHigh', { max: formatSelectedPaymentAmount(maximum) })
  }
  if (amount < 0.01) return t('payment.nativeUsdt.fiatAmountTooLow')
  if (Number(amount.toFixed(2)) !== amount) return t('payment.nativeUsdt.fiatAmountPrecision')
  return t('payment.nativeUsdt.fiatAmountInvalid')
}

watch(validAmount, () => { rejectedNativeUsdtAmount.value = null })

const amountError = computed(() => {
  if (nativeUsdtAmountError.value) return nativeUsdtAmountError.value
  if (validAmount.value <= 0) return ''
  // No method can handle this amount
  if (!enabledMethods.value.some((m) => amountFitsMethod(payBaseAmount.value, m))) {
    return t('payment.amountNoMethod')
  }
  // Selected method can't handle this amount (but others can)
  const ml = selectedLimit.value
  if (ml) {
    if (ml.single_min > 0 && payBaseAmount.value < ml.single_min) return t('payment.amountTooLow', { min: formatSelectedPaymentAmount(ml.single_min) })
    if (ml.single_max > 0 && payBaseAmount.value > ml.single_max) return t('payment.amountTooHigh', { max: formatSelectedPaymentAmount(ml.single_max) })
  }
  return ''
})

const canSubmit = computed(() =>
  validAmount.value > 0
    && amountFitsMethod(payBaseAmount.value, selectedMethod.value)
    && selectedLimit.value?.available !== false
    && !nativeUsdtAmountError.value
    && (!isNativeUsdt.value || nativeUsdtNetworks.value.some(network => network.key === selectedNativeUsdtNetwork.value))
)

const subPaymentAmount = computed(() => {
  const price = selectedPlan.value?.price ?? 0
  return subscriptionPaymentAmountForCurrency(price, selectedCurrency.value)
})

const subFeeAmount = computed(() => {
  if (feeRate.value <= 0 || subPaymentAmount.value <= 0) return 0
  return ceilPaymentAmount((subPaymentAmount.value * feeRate.value) / 100, selectedCurrency.value)
})

const subTotalAmount = computed(() => {
  if (feeRate.value <= 0 || subPaymentAmount.value <= 0) return subPaymentAmount.value
  return roundPaymentAmount(subPaymentAmount.value + subFeeAmount.value, selectedCurrency.value)
})

function subscriptionTotalAmountForCurrency(value: number, currency: string): number {
  const paymentAmount = subscriptionPaymentAmountForCurrency(value, currency)
  if (feeRate.value <= 0 || paymentAmount <= 0) return paymentAmount
  const fee = ceilPaymentAmount((paymentAmount * feeRate.value) / 100, currency)
  return roundPaymentAmount(paymentAmount + fee, currency)
}

// Subscription-specific: method options based on gateway pay amount
const subMethodOptions = computed<PaymentMethodOption[]>(() => {
  const price = selectedPlan.value?.price ?? 0
  return enabledMethods.value.filter(type => type !== 'native_usdt').map((type) => {
    const ml = visibleMethods.value[type]
    const currency = normalizePaymentCurrency(ml?.currency)
    return {
      type,
      display_name: ml?.display_name,
      fee_rate: ml?.fee_rate ?? 0,
      available: ml?.available !== false && amountFitsMethod(subscriptionTotalAmountForCurrency(price, currency), type),
    }
  })
})

const canSubmitSubscription = computed(() =>
  selectedPlan.value !== null
    && subMethodOptions.value.some(method => method.type === selectedMethod.value && method.available)
)

watch([activeTab, subMethodOptions, selectedMethod], () => {
  if (activeTab.value !== 'subscription') return
  if (subMethodOptions.value.some(method => method.type === selectedMethod.value && method.available)) return
  selectedMethod.value = subMethodOptions.value.find(method => method.available)?.type ?? ''
})

// Auto-switch to first available method when current selection can't handle the amount
watch(() => [payBaseAmount.value, selectedMethod.value] as const, ([amt, method]) => {
  if (activeTab.value !== 'recharge' || amt <= 0 || amountFitsMethod(amt, method)) return
  const available = enabledMethods.value.find((m) => amountFitsMethod(amt, m))
  if (available) selectedMethod.value = available
})

const showNativeUsdtQuote = computed(() =>
  !loading.value && paymentPhase.value === 'select' && activeTab.value === 'recharge'
    && internalPaymentEnabled.value && !checkout.value.balance_disabled
    && isNativeUsdt.value && selectedLimit.value?.available === true,
)
const nativeUsdtQuoteAmount = computed(() => {
  const value = validAmount.value
  return showNativeUsdtQuote.value && Number.isFinite(value) && value > 0 && amountFitsMethod(value, 'native_usdt')
    ? value
    : undefined
})
const nativeUsdtQuote = ref<NativeUsdtQuotePreview | null>(null)
const nativeUsdtMaxTail = computed(() => {
  const candidates = checkout.value.native_usdt_max_tail_steps ?? 1
  return candidates > 1 ? ((candidates - 1) / 100).toFixed(2) : ''
})
const nativeUsdtQuoteLoading = ref(false)
const nativeUsdtQuoteIssue = ref('')
const nativeUsdtQuoteRevision = ref(0)
const nativeUsdtQuoteRate = computed(() => nativeUsdtQuote.value?.cny_per_usdt.toLocaleString(localeCode.value, {
  minimumFractionDigits: 2,
  maximumFractionDigits: 4,
}) ?? '')
const nativeUsdtQuoteSource = computed(() => t(nativeUsdtQuote.value?.source === 'binance-p2p'
  ? 'payment.nativeUsdt.quoteSourceBinance'
  : 'payment.nativeUsdt.quoteSourceProvider'))

watch([showNativeUsdtQuote, nativeUsdtQuoteAmount, nativeUsdtQuoteRevision], ([active, amount, revision], [wasActive, , previousRevision], onCleanup) => {
  nativeUsdtQuote.value = null
  nativeUsdtQuoteIssue.value = ''
  nativeUsdtQuoteLoading.value = active
  if (!active) return

  const request = new AbortController()
  let timer: number | undefined
  const expiredMessage = 'payment.nativeUsdt.quoteExpired'
  const unavailableMessage = 'payment.nativeUsdt.quoteUnavailable'
  const isCurrent = () => !request.signal.aborted && showNativeUsdtQuote.value
    && amount === nativeUsdtQuoteAmount.value && revision === nativeUsdtQuoteRevision.value

  function refreshExpiredQuote() {
    const current = nativeUsdtQuote.value
    if (!isCurrent() || !current) return
    window.clearTimeout(timer)
    const remaining = Date.parse(current.expires_at) - Date.now()
    if (remaining <= 0) {
      void loadQuote(true)
    } else {
      timer = window.setTimeout(refreshExpiredQuote, remaining)
    }
  }

  async function loadQuote(refreshingExpired = false) {
    nativeUsdtQuote.value = null
    nativeUsdtQuoteLoading.value = true
    nativeUsdtQuoteIssue.value = refreshingExpired ? expiredMessage : ''
    try {
      const { data } = await paymentAPI.getNativeUsdtQuote(amount, request.signal)
      if (!isCurrent()) return
      const remaining = Date.parse(data.expires_at) - Date.now()
      if (!Number.isFinite(remaining) || !Number.isFinite(Date.parse(data.fetched_at))
        || !Number.isFinite(data.cny_per_usdt) || data.cny_per_usdt <= 0
        || (amount !== undefined && (!data.pay_cny || !data.base_usdt))) {
        nativeUsdtQuoteIssue.value = unavailableMessage
        return
      }
      if (remaining <= 0) {
        nativeUsdtQuoteIssue.value = expiredMessage
        return
      }
      nativeUsdtQuote.value = data
      rejectedNativeUsdtAmount.value = null
      nativeUsdtQuoteIssue.value = ''
      timer = window.setTimeout(refreshExpiredQuote, remaining)
    } catch (error: unknown) {
      if (!isCurrent()) return
      const code = extractApiErrorCode(error)
      if (code === 'INVALID_AMOUNT' && amount !== undefined) {
        rejectedNativeUsdtAmount.value = { amount, message: nativeUsdtInvalidAmountMessage(amount, error) }
      } else {
        nativeUsdtQuoteIssue.value = code === 'NATIVE_USDT_QUOTE_EXPIRED' ? expiredMessage : unavailableMessage
      }
    } finally {
      if (isCurrent()) nativeUsdtQuoteLoading.value = false
    }
  }

  onCleanup(() => {
    request.abort()
    window.clearTimeout(timer)
    document.removeEventListener('visibilitychange', refreshExpiredQuote)
  })
  document.addEventListener('visibilitychange', refreshExpiredQuote)
  if (wasActive && revision === previousRevision) {
    timer = window.setTimeout(() => void loadQuote(), 250)
  } else {
    void loadQuote()
  }
})

// Payment button class: follows selected payment method color
const paymentButtonClass = computed(() => {
  const m = selectedMethod.value
  if (!m) return 'btn-primary'
  if (isBuiltInAlipayMethod(m)) return 'btn-alipay'
  if (isBuiltInWxpayMethod(m)) return 'btn-wxpay'
  if (m === 'stripe') return 'btn-stripe'
  if (m === 'airwallex') return 'btn-airwallex'
  return 'btn-primary'
})

// Subscription confirm: platform accent colors (clean card, no gradient)
const planBadgeClass = computed(() => platformBadgeClass(selectedPlan.value?.group_platform || ''))
const planTextClass = computed(() => platformTextClass(selectedPlan.value?.group_platform || ''))

// Renewal modal state
const showRenewalModal = ref(false)
const renewGroupId = ref<number | null>(null)
const renewalPlans = computed(() => {
  if (renewGroupId.value == null) return []
  return checkout.value.plans.filter(p => p.group_id === renewGroupId.value)
})

const planValiditySuffix = computed(() => {
  if (!selectedPlan.value) return ''
  return validitySuffixOf(selectedPlan.value, t)
})

function planHasPeakRate(plan: SubscriptionPlan): boolean {
  return hasPeakRate(plan)
}

function planPeakRateLabel(plan: SubscriptionPlan): string {
  return formatPeakRateWindow(plan, serverTimezoneLabel(appStore.cachedPublicSettings?.server_utc_offset))
}

function selectPlan(plan: SubscriptionPlan) {
  selectedPlan.value = plan
  errorMessage.value = ''
}

function selectPlanFromModal(plan: SubscriptionPlan) {
  showRenewalModal.value = false
  renewGroupId.value = null
  selectedPlan.value = plan
  errorMessage.value = ''
}

function closeRenewalModal() {
  showRenewalModal.value = false
  renewGroupId.value = null
}

async function handleSubmitRecharge() {
  if (submitting.value) return
  if (!canSubmit.value) return
  if (isNativeUsdt.value) {
    await createNativeUsdtOrder()
    return
  }
  await createOrder(validAmount.value, 'balance')
}

async function createNativeUsdtOrder() {
  if (submitting.value || !selectedNativeUsdtNetwork.value || !canSubmit.value) return
  submitting.value = true
  errorMessage.value = ''
  errorHintMessage.value = ''
  nativeUsdtOrderId.value = 0
  nativeUsdtCompleted.value = false
  const network = selectedNativeUsdtNetwork.value
  const amount = validAmount.value
  const orderStorage = nativeOrderStorageKey.value
  try {
    const attemptStorage = nativeAttemptStorageKey.value
    const previous = readNativeOrderAttempt(attemptStorage)
    const key = previous?.network === network && previous.amount === amount ? previous.key : crypto.randomUUID()
    sessionStorage.setItem(attemptStorage, JSON.stringify({ key, network, amount }))
    const result = await paymentStore.createOrder({
      amount,
      payment_type: 'native_usdt',
      order_type: 'balance',
      network,
      idempotency_key: key,
    }) as CreateOrderResult
    if (!result.native_usdt || result.payment_type !== 'native_usdt' || !Number.isSafeInteger(result.order_id) || result.order_id <= 0) {
      errorMessage.value = t('payment.nativeUsdt.instructionMissing')
      return
    }
    localStorage.setItem(orderStorage, String(result.order_id))
    sessionStorage.removeItem(attemptStorage)
    if (paymentViewDisposed) return
    nativeUsdtOrderId.value = result.order_id
    paymentPhase.value = 'paying'
  } catch (error: unknown) {
    if (paymentViewDisposed) return
    const code = extractApiErrorCode(error)
    errorMessage.value = code === 'INVALID_QUOTE'
      ? t('payment.nativeUsdt.quoteInvalid')
      : extractI18nErrorMessage(error, t, 'payment.errors', t('payment.nativeUsdt.createFailed'))
    if (code === 'NATIVE_USDT_NETWORK_UNAVAILABLE') {
      try {
        checkout.value = (await paymentAPI.getCheckoutInfo()).data
      } catch {
        // Keep the selected network so the user can inspect or retry it.
      }
    }
  } finally {
    submitting.value = false
  }
}

interface NativeOrderAttempt { key: string; network: string; amount: number }

function readNativeOrderAttempt(storageKey: string): NativeOrderAttempt | null {
  try {
    const raw = sessionStorage.getItem(storageKey)
    if (!raw) return null
    const attempt: Partial<NativeOrderAttempt> | null = JSON.parse(raw)
    if (!attempt || typeof attempt.key !== 'string' || typeof attempt.network !== 'string' || typeof attempt.amount !== 'number') return null
    return { key: attempt.key, network: attempt.network, amount: attempt.amount }
  } catch {
    return null
  }
}

function onNativeUsdtOrderUpdated(order: PaymentOrder) {
  nativeUsdtCompleted.value = order.status === 'COMPLETED'
}

function leaveNativeUsdtCheckout() {
  if (localStorage.getItem(nativeOrderStorageKey.value) === String(nativeUsdtOrderId.value)) {
    localStorage.removeItem(nativeOrderStorageKey.value)
  }
  nativeUsdtOrderId.value = 0
  nativeUsdtCompleted.value = false
  paymentPhase.value = 'select'
}

function openNativeUsdtResult() {
  const orderId = nativeUsdtOrderId.value
  leaveNativeUsdtCheckout()
  void router.push({ path: '/payment/result', query: { order_id: String(orderId), native_usdt: '1' } })
}

async function confirmSubscribe() {
  if (!selectedPlan.value || !canSubmitSubscription.value || submitting.value) return
  await createOrder(selectedPlan.value.price, 'subscription', selectedPlan.value.id)
}

async function createOrder(orderAmount: number, orderType: OrderType, planId?: number, options: CreateOrderOptions = {}) {
  submitting.value = true
  errorMessage.value = ''
  errorHintMessage.value = ''
  const requestType = normalizeVisibleMethod(options.paymentType || selectedMethod.value) || options.paymentType || selectedMethod.value
  const visibleMethod = normalizeVisibleMethod(requestType) || requestType
  try {
    const payload = buildCreateOrderPayload({
      amount: orderAmount,
      paymentType: requestType,
      orderType,
      planId,
      origin: typeof window !== 'undefined' ? window.location.origin : '',
      isMobile: isMobileDevice(),
      isWechatBrowser: typeof window !== 'undefined' && /MicroMessenger/i.test(window.navigator.userAgent),
      forceQRCode: !!(checkout.value.alipay_force_qrcode && normalizeVisibleMethod(requestType) === 'alipay'),
      mobilePrecreateDeepLink: checkout.value.alipay_mobile_precreate_deep_link === true,
    })
    if (options.openid) {
      payload.openid = options.openid
    }
    if (options.wechatResumeToken) {
      payload.wechat_resume_token = options.wechatResumeToken
    }

    const result = await paymentStore.createOrder(payload) as CreateOrderResult & { resume_token?: string }
    const openWindow = (url: string) => {
      const win = window.open(url, 'paymentPopup', getPaymentPopupFeatures())
      if (!win || win.closed) {
        window.location.href = url
      }
    }
    // When user clicks the dedicated Stripe button, leave method blank so the
    // landing page renders Stripe's full Payment Element (card/link/alipay/wxpay).
    const stripeMethod = visibleMethod === 'stripe'
      ? ''
      : visibleMethod === 'wxpay' ? 'wechat_pay' : 'alipay'
    const stripeRouteUrl = result.client_secret && visibleMethod !== 'airwallex'
      ? router.resolve({
        path: '/payment/stripe',
        query: {
          order_id: String(result.order_id),
          method: stripeMethod || undefined,
          resume_token: result.resume_token || undefined,
        },
      }).href
      : ''
    const airwallexRouteUrl = result.client_secret && result.intent_id
      ? router.resolve({
        path: '/payment/airwallex',
        query: {
          order_id: String(result.order_id),
          out_trade_no: result.out_trade_no || undefined,
          resume_token: result.resume_token || undefined,
        },
      }).href
      : ''
    const decision = decidePaymentLaunch(result, {
      visibleMethod,
      orderType,
      isMobile: isMobileDevice(),
      isWechatBrowser: typeof window !== 'undefined' && /MicroMessenger/i.test(window.navigator.userAgent),
      forceQRCode: !!(checkout.value.alipay_force_qrcode && visibleMethod === 'alipay'),
      mobilePrecreateDeepLink: checkout.value.alipay_mobile_precreate_deep_link === true,
      stripePopupUrl: stripeRouteUrl,
      stripeRouteUrl,
      airwallexRouteUrl,
    })

    if (decision.kind === 'wechat_oauth' && decision.oauth?.authorize_url) {
      window.location.href = buildWechatOAuthAuthorizeUrl(decision.oauth.authorize_url, {
        paymentType: visibleMethod,
        orderType,
        planId,
        orderAmount,
      })
      return
    }

    if (decision.kind === 'unhandled') {
      applyScenarioError({ reason: 'UNHANDLED_PAYMENT_SCENARIO' }, visibleMethod)
      return
    }

    paymentState.value = decision.paymentState
    paymentPhase.value = 'paying'
    persistRecoverySnapshot(decision.recovery)

    if (decision.kind === 'stripe_popup') {
      openWindow(decision.paymentState.payUrl)
      return
    }
    if (decision.kind === 'stripe_route') {
      window.location.href = decision.paymentState.payUrl
      return
    }
    if (decision.kind === 'airwallex_route') {
      window.location.href = decision.paymentState.payUrl
      return
    }
    if (decision.kind === 'wechat_jsapi' && decision.jsapi) {
      try {
        const jsapiResult = await invokeWechatJsapiPayment(decision.jsapi as Record<string, unknown>)
        const errMsg = String(jsapiResult.err_msg || '').toLowerCase()
        if (errMsg.includes('cancel')) {
          appStore.showInfo(t('payment.qr.cancelled'))
          resetPayment()
        } else if (errMsg && !errMsg.includes('ok')) {
          resetPayment()
          const fallbackApplied = await attemptMobileQrFallback(
            { reason: 'WECHAT_JSAPI_FAILED', message: errMsg },
            {
              orderAmount,
              orderType,
              planId,
              paymentType: visibleMethod,
              attempted: options.mobileQrFallbackAttempted === true,
            },
          )
          if (!fallbackApplied) {
            applyScenarioError({ reason: 'WECHAT_JSAPI_FAILED', message: errMsg }, visibleMethod)
          }
        } else {
          const resultState = { ...decision.paymentState }
          resetPayment()
          await redirectToPaymentResult(resultState)
        }
      } catch (err: unknown) {
        resetPayment()
        const fallbackApplied = await attemptMobileQrFallback(err, {
          orderAmount,
          orderType,
          planId,
          paymentType: visibleMethod,
          attempted: options.mobileQrFallbackAttempted === true,
        })
        if (!fallbackApplied) {
          throw err
        }
      }
      return
    }
    if (decision.kind === 'redirect_waiting' && decision.paymentState.payUrl) {
      if (isMobileDevice()) {
        window.location.href = decision.paymentState.payUrl
        return
      }
      openWindow(decision.paymentState.payUrl)
    }
  } catch (err: unknown) {
    const apiErr = err as Record<string, unknown>
    if (apiErr.reason === 'TOO_MANY_PENDING') {
      const metadata = apiErr.metadata as Record<string, unknown> | undefined
      errorMessage.value = t('payment.errors.tooManyPending', { max: metadata?.max || '' })
      errorHintMessage.value = ''
    } else if (apiErr.reason === 'CANCEL_RATE_LIMITED') {
      errorMessage.value = t('payment.errors.cancelRateLimited')
      errorHintMessage.value = ''
    } else if (await attemptMobileQrFallback(err, {
      orderAmount,
      orderType,
      planId,
      paymentType: requestType,
      attempted: options.mobileQrFallbackAttempted === true,
    })) {
      return
    } else {
      const handled = applyScenarioError(
        err,
        normalizeVisibleMethod(options.paymentType || selectedMethod.value) || selectedMethod.value,
      )
      if (!handled) {
        errorMessage.value = extractI18nErrorMessage(err, t, 'payment.errors', extractApiErrorMessage(err, t('payment.result.failed')))
        errorHintMessage.value = ''
      }
      if (handled) {
        return
      }
    }
    appStore.showError(buildPaymentErrorToastMessage(errorMessage.value, errorHintMessage.value))
  } finally {
    submitting.value = false
  }
}

interface MobileQrFallbackContext {
  orderAmount: number
  orderType: OrderType
  planId?: number
  paymentType: string
  attempted: boolean
}

function shouldFallbackToDesktopQr(err: unknown, paymentMethod: string, attempted: boolean): boolean {
  if (attempted || !isMobileDevice()) {
    return false
  }

  const normalizedMethod = normalizeVisibleMethod(paymentMethod) || paymentMethod
  const reason = typeof err === 'object' && err && 'reason' in err && typeof err.reason === 'string'
    ? err.reason
    : ''
  const message = err instanceof Error
    ? err.message
    : (typeof err === 'object' && err && 'message' in err && typeof err.message === 'string'
      ? err.message
      : '')
  const normalizedMessage = message.toLowerCase()

  if (normalizedMethod === 'wxpay') {
    return reason === 'WECHAT_H5_NOT_AUTHORIZED'
      || reason === 'WECHAT_PAYMENT_MP_NOT_CONFIGURED'
      || reason === 'WECHAT_JSAPI_FAILED'
      || reason === 'PAYMENT_GATEWAY_ERROR'
      || reason === 'UNHANDLED_PAYMENT_SCENARIO'
      || normalizedMessage.includes('weixinjsbridge is unavailable')
      || normalizedMessage.includes('wechat_jsapi_unavailable')
  }

  if (normalizedMethod === 'alipay') {
    return reason === 'PAYMENT_GATEWAY_ERROR' || reason === 'UNHANDLED_PAYMENT_SCENARIO'
  }

  return false
}

async function attemptMobileQrFallback(err: unknown, context: MobileQrFallbackContext): Promise<boolean> {
  if (!shouldFallbackToDesktopQr(err, context.paymentType, context.attempted)) {
    return false
  }

  try {
    const visibleMethod = normalizeVisibleMethod(context.paymentType) || context.paymentType
    const payload = buildCreateOrderPayload({
      amount: context.orderAmount,
      paymentType: visibleMethod,
      orderType: context.orderType,
      planId: context.planId,
      origin: typeof window !== 'undefined' ? window.location.origin : '',
      isMobile: false,
      isWechatBrowser: false,
    })
    const result = await paymentStore.createOrder(payload) as CreateOrderResult & { resume_token?: string }
    const stripeMethod = visibleMethod === 'wxpay' ? 'wechat_pay' : 'alipay'
    const stripeRouteUrl = result.client_secret
      ? router.resolve({
        path: '/payment/stripe',
        query: {
          order_id: String(result.order_id),
          method: stripeMethod,
          resume_token: result.resume_token || undefined,
        },
      }).href
      : ''
    const decision = decidePaymentLaunch(result, {
      visibleMethod,
      orderType: context.orderType,
      isMobile: false,
      isWechatBrowser: false,
      stripePopupUrl: stripeRouteUrl,
      stripeRouteUrl,
    })

    if (decision.kind !== 'qr_waiting' || !decision.paymentState.qrCode) {
      return false
    }

    errorMessage.value = ''
    errorHintMessage.value = ''
    paymentState.value = decision.paymentState
    paymentPhase.value = 'paying'
    persistRecoverySnapshot(decision.recovery)
    appStore.showWarning(t('payment.errors.mobilePaymentFallbackToQr'))
    return true
  } catch {
    return false
  }
}

function applyScenarioError(err: unknown, paymentMethod: string): boolean {
  const descriptor = describePaymentScenarioError(err, {
    paymentMethod,
    isMobile: isMobileDevice(),
    isWechatBrowser: typeof window !== 'undefined' && /MicroMessenger/i.test(window.navigator.userAgent),
  })
  if (!descriptor) {
    errorMessage.value = ''
    errorHintMessage.value = ''
    return false
  }
  errorMessage.value = t(descriptor.messageKey)
  errorHintMessage.value = descriptor.hintKey ? t(descriptor.hintKey) : ''
  appStore.showError(buildPaymentErrorToastMessage(errorMessage.value, errorHintMessage.value))
  return true
}

async function resumeWechatPaymentFromQuery() {
  const resume = parseWechatResumeRoute(route.query, checkout.value.plans, validAmount.value)
  if (!resume) {
    return
  }

  selectedMethod.value = resume.paymentType
  if (resume.orderType === 'balance' && resume.orderAmount > 0) {
    amount.value = resume.orderAmount
  }
  if (resume.orderType === 'subscription' && resume.planId) {
    selectedPlan.value = checkout.value.plans.find(plan => plan.id === resume.planId) ?? null
  }

  await router.replace({ path: route.path, query: stripWechatResumeQuery(route.query) })

  if (resume.wechatResumeToken) {
    await createOrder(0, resume.orderType, resume.planId, {
      wechatResumeToken: resume.wechatResumeToken,
      paymentType: resume.paymentType,
      isResume: true,
    })
    return
  }

  if (resume.orderAmount > 0 && resume.openid) {
    await createOrder(resume.orderAmount, resume.orderType, resume.planId, {
      openid: resume.openid,
      paymentType: resume.paymentType,
      isResume: true,
    })
  }
}

onMounted(async () => {
  try {
    const rememberedNativeOrderId = Number(localStorage.getItem(nativeOrderStorageKey.value))
    if (Number.isSafeInteger(rememberedNativeOrderId) && rememberedNativeOrderId > 0 && !hasWechatResumeQuery(route.query)) {
      nativeUsdtOrderId.value = rememberedNativeOrderId
      paymentPhase.value = 'paying'
    }
    if (internalPaymentEnabled.value) {
      const res = await paymentAPI.getCheckoutInfo()
      checkout.value = res.data
    }
    const rememberedNetwork = localStorage.getItem(nativeNetworkStorageKey.value)
    if (nativeUsdtNetworks.value.some(network => network.key === rememberedNetwork)) {
      selectedNativeUsdtNetwork.value = rememberedNetwork || ''
    } else if (!rememberedNetwork && nativeUsdtNetworks.value.length === 1) {
      selectedNativeUsdtNetwork.value = nativeUsdtNetworks.value[0].key
    }
    if (enabledMethods.value.length) {
      const order: readonly string[] = METHOD_ORDER
      const sorted = [...enabledMethods.value].sort((a, b) => {
        const ai = order.indexOf(a)
        const bi = order.indexOf(b)
        return (ai === -1 ? 999 : ai) - (bi === -1 ? 999 : bi)
      })
      selectedMethod.value = sorted[0]
    }
    const interruptedNative = readNativeOrderAttempt(nativeAttemptStorageKey.value)
    if (!nativeUsdtOrderId.value && visibleMethods.value.native_usdt && interruptedNative
      && nativeUsdtNetworks.value.some(network => network.key === interruptedNative.network)) {
      selectedMethod.value = 'native_usdt'
      selectedNativeUsdtNetwork.value = interruptedNative.network
      amount.value = interruptedNative.amount
    }
    if (typeof window !== 'undefined') {
      if (hasWechatResumeQuery(route.query)) {
        removeRecoverySnapshot()
      }
      const routeResumeToken = typeof route.query.resume_token === 'string'
        ? route.query.resume_token
        : typeof route.query.wechat_resume_token === 'string'
          ? route.query.wechat_resume_token
          : undefined
      const restored = readPaymentRecoverySnapshot(
        window.localStorage.getItem(PAYMENT_RECOVERY_STORAGE_KEY),
        { resumeToken: routeResumeToken },
      )
      if (restored && internalPaymentEnabled.value) {
        paymentState.value = restored
        if (!nativeUsdtOrderId.value) paymentPhase.value = 'paying'
        const restoredMethod = normalizeVisibleMethod(restored.paymentType)
          || (visibleMethods.value[restored.paymentType] ? restored.paymentType : '')
        if (restoredMethod) {
          selectedMethod.value = restoredMethod
        }
      } else {
        removeRecoverySnapshot()
      }
    }
    if (internalPaymentEnabled.value && !nativeUsdtOrderId.value) await resumeWechatPaymentFromQuery()
    // balance_disabled → the tabs watcher above moves activeTab to the subscription tab (when enabled).
    // Handle renewal navigation: ?tab=subscription&group=123 (ignored when subscriptions are disabled)
    if (route.query.tab === 'subscription' && internalPaymentEnabled.value && subscriptionEnabled.value) {
      activeTab.value = 'subscription'
      if (route.query.group) {
        const groupId = Number(route.query.group)
        const groupPlans = checkout.value.plans.filter(p => p.group_id === groupId)
        if (groupPlans.length === 1) {
          selectedPlan.value = groupPlans[0]
        } else if (groupPlans.length > 1) {
          renewGroupId.value = groupId
          showRenewalModal.value = true
        }
      }
    }
  } catch (err: unknown) { appStore.showError(extractI18nErrorMessage(err, t, 'payment.errors', t('common.error'))) }
  finally { loading.value = false }
  // Fetch active subscriptions (uses cache, non-blocking); skipped when the subscription feature is off
  if (internalPaymentEnabled.value && subscriptionEnabled.value) {
    subscriptionStore.fetchActiveSubscriptions().catch(() => {})
  }
})

onBeforeUnmount(() => {
  paymentViewDisposed = true
})
</script>
