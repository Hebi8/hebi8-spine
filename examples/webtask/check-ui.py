"""Verify an isolated demo.cjs --serve workbench with desktop and mobile clients."""
import argparse
import os
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright


def verify(url):
    endpoint = urlsplit(url)
    if endpoint.scheme != "http" or endpoint.hostname != "127.0.0.1" or not endpoint.port:
        raise ValueError("use the loopback address printed by demo.cjs --serve")
    base = f"http://127.0.0.1:{endpoint.port}"
    errors = []
    with sync_playwright() as pw:
        browser = pw.chromium.launch(headless=True, executable_path=os.getenv("CHROME_PATH"))
        try:
            desktop = browser.new_page(viewport={"width": 1280, "height": 820})
            desktop.on("pageerror", lambda exc: errors.append(str(exc)))
            desktop.goto(base + "/#/new?mode=chat", wait_until="domcontentloaded")
            desktop.get_by_role("tab", name="Web 任务").click()
            expect(desktop.locator(".wt-compose")).to_be_visible()
            desktop.locator(".wt-compose textarea").fill("请检查报告里的公开图例。")
            desktop.get_by_text("核对账号和开场", exact=True).click()
            expect(desktop.locator(".wt-proof")).to_contain_text("离线演示")
            desktop.get_by_role("button", name="运行演示").click()
            expect(desktop.locator(".wt-card")).to_be_visible(timeout=22000)
            task_id = desktop.url.split("/")[-1]
            phone = browser.new_page(viewport={"width": 390, "height": 844})
            phone.on("pageerror", lambda exc: errors.append(str(exc)))
            phone.goto(desktop.url, wait_until="domcontentloaded")
            phone.get_by_role("button", name="转交观察与审批").click()
            phone.get_by_role("menuitemradio", name="desk-b").click()
            expect(phone.locator(".wt-card .wt-kicker")).to_contain_text("desk-b", timeout=18000)
            phone.get_by_role("button", name="允许一次").click()
            phone.close()
            expect(desktop.locator(".wt-answer")).to_contain_text("SKY-47", timeout=25000)
            expect(desktop.locator(".wt-detail .wt-sub").first).to_contain_text("h8c 已确认", timeout=15000)
            tasks = desktop.request.get(base + "/api/webtasks").json()["tasks"]
            task = next(item for item in tasks if item["id"] == task_id)
            events = task["events"]
            kinds = [event["kind"] for event in events]
            assert kinds.count("approved") == kinds.count("permission") == 1 and "gap" not in kinds
            assert any(event.get("actor") == "human" for event in events)
            assert not errors, errors
            print("OK desktop start, mobile handoff, one decision after client exit, h8c receipt")
        finally:
            browser.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("url")
    verify(parser.parse_args().url)
