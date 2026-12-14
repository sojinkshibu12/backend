"use strict";

const byId = id => document.getElementById(id);
const state = { user: null, mode: "login", screen: "overview", accounts: [], selected: "", quote: null, quoteVersion: 0, action: null, walletLoad: 0 };
const tabs = [...document.querySelectorAll("[data-screen]")];
const dateFormat = new Intl.DateTimeFormat(undefined, { dateStyle: "medium" });
let sessionRefresh = null;

function notice(id, message = "", error = false) {
  const node = byId(id);
  node.textContent = message;
  node.dataset.error = String(error);
}

async function api(path, options = {}) {
  const headers = { "X-Wallet-Request": "1" };
  const method = options.method || "GET";
  if (options.body !== undefined) headers["Content-Type"] = "application/json";
  const request = () => fetch(path, {
    method, headers, credentials: "same-origin",
    body: options.body === undefined ? undefined : JSON.stringify(options.body)
  });
  let response = await request();
  const loginRequest = (path === "/api/session" && method !== "GET") || path === "/api/users";
  if (response.status === 401 && !loginRequest && await refreshSession()) response = await request();
  const body = response.headers.get("content-type")?.includes("json") ? await response.json() : null;
  if (!response.ok) {
    if (response.status === 401 && state.user) {
      showGate("Your session expired. Sign in to continue.");
    }
    throw Object.assign(new Error(body?.detail || body?.error || "The request could not be completed."), { status: response.status });
  }
  return body;
}

function refreshSession() {
  if (sessionRefresh) return sessionRefresh;
  const refresh = async () => {
    const current = await fetch("/api/session", { credentials: "same-origin" });
    if (current.ok) return true;
    if (current.status !== 401) return false;
    const response = await fetch("/api/session/refresh", {
      method: "POST", headers: { "X-Wallet-Request": "1" }, credentials: "same-origin"
    });
    return response.ok;
  };
  sessionRefresh = (navigator.locks ? navigator.locks.request("ledgerline-session-refresh", refresh) : refresh())
    .finally(() => { sessionRefresh = null; });
  return sessionRefresh;
}

function button(text, onClick) {
  const element = document.createElement("button");
  element.type = "button";
  element.className = "button secondary small";
  element.textContent = text;
  element.addEventListener("click", onClick);
  return element;
}

function money(minor, currency) {
  if (!Number.isSafeInteger(minor)) return "Amount unavailable";
  return new Intl.NumberFormat(undefined, { style: "currency", currency, minimumFractionDigits: 2 }).format(minor / 100);
}

function minorUnits(value) {
  const raw = value.trim();
  if (!/^\d{1,7}(\.\d{1,2})?$/.test(raw)) throw new Error("Enter a positive amount with up to two decimal places.");
  const [whole, fraction = ""] = raw.split(".");
  const amount = Number(whole) * 100 + Number(fraction.padEnd(2, "0"));
  if (amount <= 0) throw new Error("Enter an amount greater than zero.");
  return amount;
}

function label(value) {
  return value ? value[0].toUpperCase() + value.slice(1) : "—";
}

function row(target, values, status, action) {
  const tr = document.createElement("tr");
  for (const value of values) {
    const td = tr.insertCell();
    td.textContent = value;
  }
  const pill = document.createElement("span");
  pill.className = "pill";
  if (["pending", "failed", "canceled"].includes(status)) pill.classList.add(status);
  pill.textContent = label(status);
  tr.insertCell().append(pill);
  const actionCell = tr.insertCell();
  if (action) actionCell.append(action);
  byId(target).append(tr);
}

function busy(form, statusId, perform) {
  return async event => {
    event?.preventDefault();
    const submit = form.querySelector('button[type="submit"]');
    if (submit.disabled) return;
    submit.disabled = true;
    notice(statusId);
    try {
      await perform(Object.fromEntries(new FormData(form)));
    } catch (error) {
      notice(statusId, error.message, true);
    } finally {
      submit.disabled = false;
    }
  };
}

function requestID(form, fields) {
  const fingerprint = JSON.stringify(fields);
  if (form.dataset.request !== fingerprint) {
    form.dataset.request = fingerprint;
    form.dataset.id = crypto.randomUUID();
  }
  return form.dataset.id;
}

function clearRequest(form) {
  delete form.dataset.request;
  delete form.dataset.id;
}

function showGate(message = "") {
  state.user = null;
  state.accounts = [];
  state.selected = "";
  state.quote = null;
  state.quoteVersion++;
  state.walletLoad++;
  byId("action-dialog").close();
  byId("shell").hidden = true;
  byId("gate").hidden = false;
  byId("loading").hidden = true;
  for (const id of ["auth-form", "action-form", "quote-form", "bank-form"]) {
    byId(id).reset();
    clearRequest(byId(id));
  }
  for (const id of ["wallet-select", "pay-wallet-select", "activity-rows", "payment-rows", "bank-rows", "bank-wallet-select", "demo-bank-select"]) byId(id).replaceChildren();
  notice("bank-notice");
  byId("quote-result").hidden = true;
  chooseMode("login");
  notice("app-status");
  notice("auth-status", message, !!message);
}

function chooseMode(mode) {
  state.mode = mode;
  const register = mode === "register";
  byId("gate-title").textContent = register ? "Open your wallet." : "Welcome back.";
  byId("gate-subtitle").textContent = register ? "Create your account and choose your first wallet currency." : "Sign in to manage your wallets and payments.";
  byId("start-currency").hidden = !register;
  const password = byId("auth-form").elements.password;
  password.autocomplete = register ? "new-password" : "current-password";
  password.minLength = register ? 12 : 1;
  password.placeholder = register ? "At least 12 characters" : "Your password";
  byId("auth-submit").textContent = register ? "Create account" : "Sign in";
  for (const button of document.querySelectorAll("[data-mode]")) {
    button.classList.toggle("active", button.dataset.mode === mode);
    button.setAttribute("aria-pressed", String(button.dataset.mode === mode));
  }
  notice("auth-status");
}

async function showApp(user, screen = "overview") {
  state.user = user;
  byId("profile-email").textContent = user.email;
  byId("avatar").textContent = user.email.slice(0, 1).toUpperCase();
  byId("demo-funds").hidden = !user.demo_ledger;
  byId("gate").hidden = true;
  byId("loading").hidden = true;
  byId("shell").hidden = false;
  await showScreen(screen);
}

async function showScreen(screen) {
  if (!state.user) return;
  state.screen = screen;
  for (const tab of tabs) {
    const current = tab.dataset.screen === screen;
    byId(tab.dataset.screen).hidden = !current;
    if (current) tab.setAttribute("aria-current", "page");
    else tab.removeAttribute("aria-current");
  }
  if (screen === "overview" || screen === "payments") await loadAccounts();
  if (screen === "banks") {
    await loadAccounts(false);
    await loadBanks();
  }
  if (screen === "exchange") await loadAccounts(false);
}

async function loadAccounts(loadDetails = true) {
  const user = state.user;
  const accounts = await api("/api/accounts");
  if (!state.user || state.user.id !== user?.id) return;
  state.accounts = accounts;
  if (!accounts.some(account => account.id === state.selected)) state.selected = accounts[0]?.id || "";
  for (const id of ["wallet-select", "pay-wallet-select"]) {
    const select = byId(id);
    select.replaceChildren(...accounts.map(account => new Option(account.name + " · " + account.currency, account.id)));
    select.value = state.selected;
  }
  if (loadDetails) await loadWallet();
}

async function loadWallet() {
  const id = state.selected;
  const screen = state.screen;
  const payments = screen === "payments";
  const rows = payments ? "payment-rows" : "activity-rows";
  const empty = payments ? "payment-empty" : "activity-empty";
  const request = ++state.walletLoad;
  const account = state.accounts.find(item => item.id === id);
  for (const name of ["send-money", "copy-wallet", "demo-funds"]) byId(name).disabled = !account;
  byId("pay-wallet").disabled = !account || account.status !== "active";
  byId("balance").textContent = "—";
  byId("pay-wallet-balance").textContent = "";
  byId("wallet-name").textContent = account ? account.name : "Add a wallet to get started.";
  byId(rows).replaceChildren();
  byId(empty).hidden = !!account;
  if (!account) return;
  const base = "/api/accounts/" + encodeURIComponent(id);
  const [balance, transactions, entries] = await Promise.all([
    api(base + "/balance"), api(base + "/transactions?limit=25"), api(base + "/ledger?limit=100")
  ]);
  if (request !== state.walletLoad || screen !== state.screen) return;
  byId("balance").textContent = money(balance.available_balance, account.currency);
  byId("pay-wallet-balance").textContent = "Available balance: " + money(balance.available_balance, account.currency);
  const visible = payments ? transactions.filter(item => ["transfer", "reversal"].includes(item.transaction_type)) : transactions;
  byId(empty).hidden = visible.length > 0;
  const movements = new Map(entries.map(entry => [entry.transaction_id, entry]));
  for (const item of visible) {
    const entry = movements.get(item.id);
    const action = item.transaction_type === "transfer" && item.status === "posted" && entry?.entry_type === "credit"
      ? button("Return transfer", () => openAction("reverse", item)) : null;
    const amount = entry ? money(entry.amount_minor, entry.currency) : money(item.amount_minor, item.currency);
    const signedAmount = entry?.entry_type === "debit" ? "−" + amount : entry?.entry_type === "credit" ? "+" + amount : amount;
    row(rows, [label(item.transaction_type), dateFormat.format(new Date(item.created_at)), signedAmount], item.status, action);
  }
}

async function loadBanks() {
  const user = state.user;
  const { banks, links } = await api("/api/demo-banks");
  if (!state.user || state.user.id !== user?.id || state.screen !== "banks") return;
  const wallets = state.accounts.filter(wallet => wallet.currency === "INR" && wallet.status === "active");
  byId("demo-bank-select").replaceChildren(...banks.map(bank => new Option(bank.name, bank.code)));
  byId("bank-wallet-select").replaceChildren(...wallets.map(wallet => new Option(wallet.name, wallet.id)));
  byId("bank-form").querySelector('button[type="submit"]').disabled = !wallets.length || !banks.length;
  if (!wallets.length) notice("bank-notice", "Open an active INR wallet to connect a demo bank.");
  byId("bank-rows").replaceChildren();
  byId("bank-empty").hidden = links.length > 0;
  for (const link of links) {
    const bank = banks.find(bank => bank.code === link.bank_code);
    const wallet = state.accounts.find(wallet => wallet.id === link.wallet_id);
    const unlink = button("Disconnect", run(async () => {
      await api("/api/demo-bank-links/" + encodeURIComponent(link.id), { method: "DELETE" });
      await loadBanks();
      notice("bank-notice", "Demo bank disconnected.");
    }, "bank-notice"));
    row("bank-rows", [bank.name, wallet?.name || "INR wallet", "DEMO-" + link.id.slice(-6).toUpperCase()], "connected", unlink);
  }
}

function openAction(type, item) {
  const wallet = state.accounts.find(account => account.id === state.selected);
  state.action = { type, item, wallet };
  const form = byId("action-form");
  form.reset();
  clearRequest(form);
  const settings = {
    wallet: ["Add wallet", "Open a wallet in a currency you do not hold yet.", "Create wallet", ["name", "currency"]],
    transfer: ["Send money", "Send funds from your " + (wallet?.currency || "") + " wallet to another wallet in the same currency.", "Send transfer", ["recipient", "amount"]],
    demo: ["Add demo funds", "Credit development funds to the selected wallet.", "Add demo funds", ["amount"]],
    reverse: ["Return transfer", "This posts a compensating debit and returns " + (item ? money(item.amount_minor, item.currency) : "") + " to the original sender.", "Return transfer", []]
  };
  const [title, detail, submit, fields] = settings[type];
  byId("dialog-title").textContent = title;
  byId("dialog-detail").textContent = detail;
  byId("dialog-submit").textContent = submit;
  for (const field of ["name", "currency", "recipient", "amount"]) {
    const active = fields.includes(field);
    byId("dialog-" + field).hidden = !active;
    form.elements[field].disabled = !active;
    form.elements[field].required = active;
  }
  notice("dialog-status");
  byId("action-dialog").showModal();
}

function run(action, statusId = "app-status") {
  return async () => {
    try {
      await action();
    } catch (error) {
      if (state.user) notice(statusId, error.message, true);
    }
  };
}

document.querySelectorAll("[data-mode]").forEach(node => node.addEventListener("click", () => chooseMode(node.dataset.mode)));
byId("auth-form").addEventListener("submit", busy(byId("auth-form"), "auth-status", async fields => {
  if (state.mode === "register") await api("/api/users", { method: "POST", body: fields });
  await api("/api/session", { method: "POST", body: fields });
  byId("auth-form").reset();
  await showApp(await api("/api/session"));
}));
tabs.forEach(tab => tab.addEventListener("click", run(() => {
  notice("app-status");
  return showScreen(tab.dataset.screen);
})));
byId("logout").addEventListener("click", run(async () => {
  await api("/api/session", { method: "DELETE" });
  showGate();
  chooseMode("login");
}));
for (const id of ["wallet-select", "pay-wallet-select"]) {
  byId(id).addEventListener("change", run(async () => {
    state.selected = byId(id).value;
    await loadWallet();
  }));
}
byId("new-wallet").addEventListener("click", () => openAction("wallet"));
byId("send-money").addEventListener("click", () => openAction("transfer"));
byId("pay-wallet").addEventListener("click", () => openAction("transfer"));
byId("demo-funds").addEventListener("click", () => openAction("demo"));
byId("refresh-wallet").addEventListener("click", run(() => loadAccounts()));
byId("copy-wallet").addEventListener("click", run(async () => {
  await navigator.clipboard.writeText(state.selected);
  notice("app-status", "Wallet ID copied.");
}));
byId("close-dialog").addEventListener("click", () => byId("action-dialog").close());
byId("action-form").addEventListener("submit", busy(byId("action-form"), "dialog-status", async fields => {
  const { type, item, wallet } = state.action;
  const post = (path, body) => api(path, { method: "POST", body });
  let message;
  switch (type) {
    case "wallet": {
      const created = await post("/api/accounts", { name: fields.name, currency: fields.currency });
      state.selected = created.id;
      message = "Wallet opened.";
      break;
    }
    case "transfer": {
      const body = { from_account_id: wallet.id, to_account_id: fields.recipient.trim(), amount_minor: minorUnits(fields.amount), currency: wallet.currency };
      await post("/api/transactions/transfer", { ...body, reference_id: requestID(byId("action-form"), body) });
      message = "Transfer posted.";
      break;
    }
    case "demo": {
      const body = { account_id: wallet.id, amount_minor: minorUnits(fields.amount), currency: wallet.currency };
      await post("/api/transactions/deposit", { ...body, reference_id: requestID(byId("action-form"), body) });
      message = "Demo funds added.";
      break;
    }
    case "reverse":
      await post("/api/transactions/" + encodeURIComponent(item.id) + "/reversal", {});
      message = "Transfer returned.";
      break;
  }
  byId("action-dialog").close();
  notice("app-status", message);
  await run(() => loadAccounts())();
}));
byId("refresh-payments").addEventListener("click", run(() => loadWallet()));
byId("bank-form").addEventListener("submit", busy(byId("bank-form"), "bank-notice", async fields => {
  await api("/api/demo-bank-links", { method: "POST", body: fields });
  await loadBanks();
  notice("bank-notice", "Demo bank connected.");
}));
byId("quote-form").addEventListener("input", () => {
  state.quote = null;
  state.quoteVersion++;
  byId("quote-result").hidden = true;
  notice("exchange-notice");
});
byId("quote-form").addEventListener("submit", busy(byId("quote-form"), "exchange-notice", async fields => {
  byId("quote-result").hidden = true;
  const version = state.quoteVersion;
  const query = new URLSearchParams({ base: fields.base, quote: fields.quote, amount_minor: minorUnits(fields.amount) });
  const quote = await api("/api/fx/quote?" + query);
  if (version !== state.quoteVersion) return;
  state.quote = quote;
  const from = state.accounts.find(account => account.currency === quote.base);
  const to = state.accounts.find(account => account.currency === quote.quote);
  byId("quote-amount").textContent = money(quote.converted_minor, quote.quote);
  byId("quote-rate").textContent = "1 " + quote.base + " = " + quote.rate + " " + quote.quote +
    " · " + quote.source + (quote.date ? " · " + quote.date : "");
  byId("convert-wallet").hidden = !(quote.executable && from && to);
  byId("quote-result").hidden = false;
  if (!quote.executable) notice("exchange-notice", "This is an estimate. Wallet conversion requires a configured wallet rate.");
  else if (!from || !to) notice("exchange-notice", "Open wallets in both currencies to convert.");
}));
byId("convert-wallet").addEventListener("click", run(async () => {
  const quote = state.quote;
  const control = byId("convert-wallet");
  if (!quote?.executable || control.disabled) return;
  const from = state.accounts.find(account => account.currency === quote.base);
  const to = state.accounts.find(account => account.currency === quote.quote);
  if (!from || !to) return;
  control.disabled = true;
  try {
    const body = { base: quote.base, quote: quote.quote, amount_minor: quote.amount_minor,
      converted_minor: quote.converted_minor, from_account_id: from.id, to_account_id: to.id };
    await api("/api/fx/convert", { method: "POST", body: { ...body, request_id: requestID(byId("quote-form"), body) } });
    state.quote = null;
    clearRequest(byId("quote-form"));
    byId("quote-result").hidden = true;
    notice("exchange-notice", "Wallet conversion posted.");
  } finally {
    control.disabled = false;
  }
}, "exchange-notice"));

async function boot() {
  let user;
  try {
    user = await api("/api/session");
  } catch (error) {
    showGate(error.status === 401 ? "" : "Could not reach the wallet server.");
    return;
  }
  await run(() => showApp(user))();
}

boot();
