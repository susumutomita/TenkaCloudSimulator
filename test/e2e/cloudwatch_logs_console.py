"""Actual Cloudscape Logs view; run after integration wires/builds the component."""
import json
import hashlib
import os
import re
import shutil
import time
from datetime import datetime, timezone
from pathlib import Path

from check import REPORTS, assert_reflow, expect, running, sync_playwright
from cloudwatch_logs import client


def utc(milliseconds):
    return datetime.fromtimestamp(milliseconds / 1000, timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def read_events(page, logs, crumbs, audit):
    """Open an event, narrow the shown page, and read a time range in pages."""
    group, stream = "/aws/console-example", "history"
    # Whole seconds, and old enough for each relative range to leave them out.
    first = (int(time.time()) - 7200) * 1000
    record = json.dumps({"level": "ERROR", "sensor": "fridge-7"}, indent=2)
    messages = [record] + [f"entry {number:03}" for number in range(1, 151)]
    logs.create_log_stream(logGroupName=group, logStreamName=stream)
    logs.put_log_events(logGroupName=group, logStreamName=stream, logEvents=[
        {"timestamp": first + second * 1000, "message": message} for second, message in enumerate(messages)])
    crumbs.get_by_role("link", name=group, exact=True).click()
    page.get_by_role("link", name=stream, exact=True).click()
    table = page.get_by_role("table", name="Log events", exact=True)
    # The first row holds the column headings.
    def shown(expected):
        expect(table.get_by_role("row")).to_have_count(len(expected) + 1)
        for row, message in ((1, expected[0]), (len(expected), expected[-1])):
            expect(table.get_by_role("row").nth(row).get_by_role("cell").nth(2)).to_have_text(message)
    shown(messages[:100])

    # A closed row shows one line, an open row the whole message.
    toggle = page.get_by_role("button", name="Event details: " + utc(first) + " (1)", exact=True)
    text = table.locator(".log-event-message").first
    height = text.bounding_box()["height"]
    assert height < 30 and text.evaluate("node => getComputedStyle(node).whiteSpace") == "normal", "A closed row must run the lines of its message together"
    expect(toggle).to_have_attribute("aria-expanded", "false")
    toggle.press("Enter")
    expect(toggle).to_have_attribute("aria-expanded", "true")
    assert text.bounding_box()["height"] > 3 * height, "The open event does not show its lines"
    assert text.inner_text() == record
    audit("log-event-open")
    ingested = logs.get_log_events(logGroupName=group, logStreamName=stream, startFromHead=True, limit=1)["events"][0]["ingestionTime"]
    expect(table.get_by_role("row").nth(1)).to_contain_text("Ingestion time: " + utc(ingested))
    expect(page.get_by_role("button", name=re.compile("^Event details: ")).nth(1)).to_have_attribute("aria-expanded", "false")

    # The text filter covers this page only and sends no request.
    reads = []
    page.on("request", lambda request: reads.append(request.post_data_json) if request.headers.get("x-amz-target") == "Logs_20140328.GetLogEvents" else None)
    find = page.get_by_role("searchbox", name="Filter the shown events", exact=True)
    find.fill("entry 09")
    shown(messages[90:100])
    find.fill("entry 150")
    expect(page.get_by_text("No event on this page has this text.", exact=True)).to_be_visible()
    assert reads == []
    # The next page keeps the text, and the button keeps the keyboard focus.
    more = page.get_by_role("button", name="Next events", exact=True)
    more.press("Enter")
    shown(messages[150:])
    expect(more).to_be_focused()
    find.fill("")
    shown(messages[100:])

    # The range reads the stream again. Its bounds stay the same on the next page.
    def absolute(start, end):
        page.get_by_role("button", name=re.compile(r"Time range \(UTC\)")).click()
        dialog = page.get_by_role("dialog")
        dialog.get_by_role("button", name="Absolute mode", exact=True).click()
        for label, moment in (("Start", start), ("End", end)):
            day, clock = utc(moment)[:19].split("T")
            dialog.get_by_label(label + " date", exact=True).fill(day)
            dialog.get_by_label(label + " time", exact=True).fill(clock)
        dialog.get_by_role("button", name="Apply", exact=True).press("Enter")
        return dialog
    del reads[:]
    picker = page.get_by_role("button", name=re.compile(r"Time range \(UTC\)"))
    expect(picker).to_contain_text("All time")
    picker.click()
    page.get_by_role("dialog").get_by_role("button", name="Apply", exact=True).click()
    expect(page.get_by_role("dialog").get_by_text("Choose a time range.", exact=True).first).to_be_visible()
    page.get_by_role("dialog").get_by_role("button", name="Cancel", exact=True).click()
    expect(absolute(first + 9000, first + 5000).get_by_text("The start must not be after the end.", exact=True).first).to_be_visible()
    assert reads == []
    audit("log-time-range")
    page.get_by_role("dialog").get_by_role("button", name="Cancel", exact=True).click()
    # The range is shown with its events: not before the reply, and not after a failed read.
    failed = []
    def fail_read(route):
        if route.request.headers.get("x-amz-target") == "Logs_20140328.GetLogEvents":
            failed.append(route)
            route.fulfill(status=500, content_type="application/x-amz-json-1.1", body='{"__type":"InternalFailure","message":"Injected failure"}')
        else:
            route.fallback()
    page.route("**/*", fail_read)
    absolute(first + 5000, first + 129000)
    expect(page.get_by_text(re.compile("Injected failure"))).to_be_visible()
    page.unroute("**/*", fail_read)
    assert len(failed) == 1
    expect(picker).to_contain_text("All time")
    shown(messages[100:])
    del reads[:]
    absolute(first + 5000, first + 129000)
    shown(messages[5:105])
    expect(picker).to_be_focused()
    expect(picker).not_to_contain_text("All time")
    page.get_by_role("button", name="Next events", exact=True).click()
    shown(messages[105:130])
    page.get_by_role("button", name="Refresh CloudWatch Logs", exact=True).click()
    shown(messages[5:105])
    # The form for new events leads back to the stream and its range.
    page.get_by_role("button", name="Add log events (simulator)", exact=True).click()
    crumbs.get_by_role("link", name=stream, exact=True).click()
    shown(messages[5:105])
    page.get_by_role("button", name="Add log events (simulator)", exact=True).click()
    page.get_by_label("Log events JSON", exact=True).fill(json.dumps([{"timestamp": first + 200000, "message": "outside the range"}]))
    page.get_by_role("button", name="Send events", exact=True).click()
    shown(messages[5:105])
    messages.append("outside the range")
    assert [(read["startTime"], read["endTime"]) for read in reads] == [(first + 5000, first + 130000)] * 5, reads

    page.get_by_role("button", name=re.compile(r"Time range \(UTC\)")).click()
    page.get_by_role("dialog").get_by_role("button", name="Relative mode", exact=True).click()
    page.get_by_role("radio", name="Last 1 hour", exact=True).check()
    before = int(time.time() * 1000)
    page.get_by_role("dialog").get_by_role("button", name="Apply", exact=True).click()
    expect(page.get_by_text("No log events in this page.", exact=True)).to_be_visible()
    assert before <= reads[-1]["startTime"] + 3600000 <= int(time.time() * 1000) and "endTime" not in reads[-1], reads[-1]
    page.get_by_role("button", name=re.compile(r"Time range \(UTC\)")).click()
    page.get_by_role("dialog").get_by_role("button", name="Clear and dismiss", exact=True).click()
    shown(messages[:100])
    page.get_by_role("button", name="Expand all", exact=True).click()
    expect(page.locator('button[aria-expanded="true"][aria-label^="Event details: "]')).to_have_count(100)
    page.get_by_role("button", name="Collapse all", exact=True).click()
    expect(page.locator('button[aria-expanded="true"][aria-label^="Event details: "]')).to_have_count(0)
    # The next stream starts without the range of this one.
    page.get_by_role("button", name=re.compile(r"Time range \(UTC\)")).click()
    page.get_by_role("radio", name="Last 1 hour", exact=True).check()
    page.get_by_role("dialog").get_by_role("button", name="Apply", exact=True).click()
    expect(picker).not_to_contain_text("All time")
    crumbs.get_by_role("link", name=group, exact=True).click()
    page.get_by_role("link", name="application", exact=True).click()
    expect(picker).to_contain_text("All time")


def run():
    console_source=(Path(__file__).resolve().parents[2]/"tools/console/src/main.jsx").read_text()
    assert console_source.count("service==='logs'?<CloudWatchLogsView")==1, "Exactly one actual Logs content branch is required"
    assert console_source.count("service==='kms'?<KMSView")==1, "Exactly one actual KMS content branch is required"
    for name in ("cloudwatch-logs-events-desktop.png", "cloudwatch-logs-events-mobile.png", "cloudwatch-logs-events-mobile-scrolled.png", "cloudwatch-logs-a11y.json"):
        (REPORTS/name).unlink(missing_ok=True)
    # The canonical pinned audit asset is supplied by the host, never downloaded
    # by the running simulator or substituted with an empty checker.
    axe_path=Path(os.environ["AXE_SCRIPT"])
    provenance=json.loads((axe_path.parent/"provenance.json").read_text())
    assert hashlib.sha256(axe_path.read_bytes()).hexdigest()==provenance["bundleSha256"]
    axe=axe_path.read_text()
    audits=[]
    with running(authenticated=True) as (endpoint, token), sync_playwright() as playwright:
        logs = client(endpoint, token)
        browser = playwright.chromium.launch(
            executable_path=os.environ.get("CHROMIUM_EXECUTABLE") or shutil.which("chromium"),
            args=["--no-sandbox"])
        try:
            context = browser.new_context(viewport={"width": 1440, "height": 1000}, reduced_motion="reduce")
            page = context.new_page()
            def audit(name):
                page.evaluate(axe)
                result=page.evaluate("async()=>await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21aa']}})")
                audits.append({"screen":name,"violations":result["violations"],"passes":len(result["passes"])})
                assert result["violations"]==[],[(v["id"],len(v["nodes"])) for v in result["violations"]]
            errors, outside = [], []
            page.on("pageerror", lambda error: errors.append(str(error)))
            def local_only(route):
                if route.request.url.startswith(endpoint + "/"):
                    route.continue_()
                else:
                    outside.append(route.request.url)
                    route.abort()
            page.route("**/*", local_only)
            page.goto(endpoint + "/_simulator/console/")
            page.get_by_label("Access token", exact=True).fill(token)
            page.get_by_role("button", name="Open sandbox", exact=True).click()
            def open_logs():
                page.get_by_role("button", name="Services", exact=True).click()
                expect(page.get_by_role("menuitem", name="CloudWatch", exact=True)).to_have_count(1)
                expect(page.get_by_role("menuitem", name="CloudWatch Logs", exact=True)).to_have_count(0)
                page.get_by_role("menuitem", name="CloudWatch", exact=True).click()
                expect(page).to_have_url(re.compile(r"#/cloudwatch(?:/logs)?\?"))
                log_groups = page.get_by_role("link", name="Log management", exact=True)
                open_navigation = page.get_by_role("button", name="Toggle service navigation", exact=True)
                if open_navigation.is_visible():
                    open_navigation.click()
                log_groups.click()

            crumbs = page.get_by_role("navigation", name="Breadcrumbs", exact=True)
            def location(*trail):
                expect(crumbs.get_by_role("listitem")).to_have_text(["Console Home", "CloudWatch", "Log management", *trail])

            open_logs()
            expect(page.get_by_role("heading", name=re.compile(r"^Log groups"))).to_be_visible()
            location()
            # Exercise the other merged native service, not merely its import/menu.
            page.get_by_role("button", name="Services", exact=True).click()
            with page.expect_response(lambda response:response.request.headers.get("x-amz-target")=="TrentService.ListKeys") as keys_response:
                page.get_by_role("menuitem", name="Key Management Service", exact=True).click()
            assert keys_response.value.status==200
            expect(page.get_by_role("heading", name=re.compile(r"^Customer managed keys"))).to_be_visible()
            expect(page.locator('[data-cloudwatch-motion]')).to_have_count(0)
            assert not page.evaluate("document.body.classList.contains('awsui-motion-disabled')"), 'CloudWatch motion escaped its retired view'
            expect(page.get_by_role("table", name="Customer managed keys", exact=True)).to_be_visible()
            expect(page.get_by_role("heading", name="No customer managed keys", exact=True)).to_be_visible()
            expect(page.get_by_role("button", name="Refresh keys", exact=True)).to_be_enabled()
            open_logs()
            expect(page.get_by_role("heading", name=re.compile(r"^Log groups"))).to_be_visible()
            # Sample the normal first180ms rather than disabling browser
            # animation or retrying a failed contrast assertion.
            samples = page.evaluate("""() => new Promise(resolve => {
                const start=performance.now(), samples=[];
                function sample(){
                    const root=document.querySelector('[data-cloudwatch-motion]');
                    const alert=root?.querySelector('[class*="awsui_alert_"]');
                    samples.push({opacity:alert?getComputedStyle(alert).opacity:null,
                        scoped:!!root?.classList.contains('awsui-motion-disabled'),
                        bodyDisabled:document.body.classList.contains('awsui-motion-disabled')});
                    if(performance.now()-start<180)requestAnimationFrame(sample);else resolve(samples);
                }sample();
            })""")
            assert samples and all(s['opacity']=='1' and s['scoped'] and not s['bodyDisabled'] for s in samples), 'CloudWatch alert lost first-paint contrast or changed global motion'
            (REPORTS/"cloudwatch-initial-motion.json").write_text(json.dumps(samples,indent=2)+"\n")
            audit("log-groups")
            page.get_by_role("button", name="Create log group", exact=True).click()
            page.get_by_label("Log group name", exact=True).fill("/aws/console-example")
            audit("create-log-group")
            page.get_by_label("Log group name", exact=True).press("Enter")
            expect(page.get_by_role("link", name="/aws/console-example", exact=True)).to_be_visible()
            assert logs.describe_log_groups()["logGroups"][0]["logGroupName"] == "/aws/console-example"
            page.get_by_role("link", name="/aws/console-example", exact=True).click()
            group = logs.describe_log_groups()["logGroups"][0]
            details = page.locator('[class*="awsui_container_"]').filter(has=page.get_by_role("heading", name="Log group details", exact=True))
            for label, value in (("ARN", group["logGroupArn"]), ("Creation time (UTC)", utc(group["creationTime"])),
                                 ("Log class", "STANDARD"), ("Retention", "Never expire")):
                expect(details.locator("dt", has_text=label).locator("xpath=following-sibling::dd[1]")).to_have_text(value)
            location("/aws/console-example")
            # The group was made again elsewhere: its details follow with a refresh.
            logs.delete_log_group(logGroupName="/aws/console-example")
            time.sleep(0.01)
            logs.create_log_group(logGroupName="/aws/console-example")
            logs.put_retention_policy(logGroupName="/aws/console-example", retentionInDays=7)
            again = utc(logs.describe_log_groups()["logGroups"][0]["creationTime"])
            assert again != utc(group["creationTime"])
            page.get_by_role("button", name="Refresh CloudWatch Logs", exact=True).click()
            expect(details.locator("dt", has_text="Creation time (UTC)").locator("xpath=following-sibling::dd[1]")).to_have_text(again)
            expect(details.locator("dt", has_text="Retention").locator("xpath=following-sibling::dd[1]")).to_have_text("7 days")
            # In a new tab a breadcrumb of this view opens the list of log groups.
            address = crumbs.get_by_role("link", name="Log management", exact=True).get_attribute("href")
            page.get_by_role("button", name="Create log stream", exact=True).click()
            tab = context.new_page()
            tab.route("**/*", local_only)
            tab.goto(endpoint + "/_simulator/console/" + crumbs.get_by_role("link", name="/aws/console-example", exact=True).get_attribute("href"))
            expect(tab.get_by_role("link", name="/aws/console-example", exact=True)).to_be_visible()
            expect(tab.get_by_role("navigation", name="Breadcrumbs", exact=True).get_by_role("listitem")).to_have_text(["Console Home", "CloudWatch", "Log management"])
            assert address in tab.url
            tab.close()
            page.get_by_role("button", name="Cancel", exact=True).click()
            page.get_by_role("button", name="Create log stream", exact=True).click()
            location("/aws/console-example", "Create log stream")
            crumbs.get_by_role("link", name="/aws/console-example", exact=True).click()
            expect(page.get_by_role("heading", name=re.compile(r"^Log streams"))).to_be_visible()
            page.get_by_role("button", name="Create log stream", exact=True).click()
            page.get_by_label("Log stream name", exact=True).fill("application")
            # A breadcrumb does nothing while the change is being saved.
            held = []
            def hold_create(route):
                if route.request.headers.get("x-amz-target") == "Logs_20140328.CreateLogStream":
                    held.append(route)
                else:
                    route.fallback()
            page.route("**/*", hold_create)
            with page.expect_request(lambda request: request.headers.get("x-amz-target") == "Logs_20140328.CreateLogStream"):
                page.get_by_label("Log stream name", exact=True).press("Enter")
            crumbs.get_by_role("link", name="Log management", exact=True).click()
            crumbs.get_by_role("link", name="/aws/console-example", exact=True).click()
            expect(page.get_by_role("heading", name="Create log stream", exact=True)).to_be_visible()
            location("/aws/console-example", "Create log stream")
            assert len(held) == 1
            held.pop().fallback()
            page.unroute("**/*", hold_create)
            expect(page.get_by_role("link", name="application", exact=True)).to_be_visible()
            audit("log-streams")
            assert logs.describe_log_streams(logGroupName="/aws/console-example")["logStreams"][0]["logStreamName"] == "application"
            now = int(time.time() * 1000)
            logs.put_log_events(logGroupName="/aws/console-example", logStreamName="application",
                                logEvents=[{"timestamp": now, "message": "<script>dummy markup remains text</script>"}])
            # Hold one genuine native response; navigate within the same mounted
            # component, then release it. The old result must not replace the
            # newer group view or leave it loading. No fetch/data is fabricated.
            pending=[]
            def hold_event_read(route):
                if route.request.headers.get("x-amz-target")=="Logs_20140328.GetLogEvents" and not pending:
                    pending.append(route)
                else:
                    route.fallback()
            page.route(endpoint+"/",hold_event_read)
            page.get_by_role("link", name="application", exact=True).click()
            deadline=time.monotonic()+5
            while not pending:
                assert time.monotonic()<deadline, "GetLogEvents was not routed"
                page.wait_for_timeout(10)
            crumbs.get_by_role("link", name="Log management", exact=True).click()
            expect(page.get_by_role("heading", name=re.compile(r"^Log groups"))).to_be_visible()
            with page.expect_response(lambda response:response.request.headers.get("x-amz-target")=="Logs_20140328.GetLogEvents"):
                pending[0].continue_()
            page.unroute(endpoint+"/",hold_event_read)
            expect(page.get_by_role("heading", name=re.compile(r"^Log groups"))).to_be_visible()
            expect(page.get_by_role("button", name="Refresh CloudWatch Logs", exact=True)).to_be_enabled()
            expect(page.get_by_text("<script>dummy markup remains text</script>", exact=True)).to_have_count(0)
            page.get_by_role("link", name="/aws/console-example", exact=True).click()
            page.get_by_role("link", name="application", exact=True).click()
            expect(page.get_by_text("<script>dummy markup remains text</script>", exact=True)).to_be_visible()
            page.get_by_role("button", name="Add log events (simulator)", exact=True).click()
            page.get_by_label("Log events JSON", exact=True).fill(json.dumps([
                {"timestamp": now + 1, "message": "Created from the simulator ingestion helper"}]))
            page.get_by_role("button", name="Send events", exact=True).click()
            expect(page.get_by_text("Created from the simulator ingestion helper", exact=True)).to_be_visible()
            audit("log-events-desktop")
            assert len(logs.get_log_events(logGroupName="/aws/console-example", logStreamName="application")["events"]) == 2
            location("/aws/console-example", "application")
            read_events(page, logs, crumbs, audit)
            assert_reflow(page)
            page.screenshot(path=str(REPORTS / "cloudwatch-logs-events-desktop.png"), full_page=True)
            page.set_viewport_size({"width": 390, "height": 844})
            assert_reflow(page)
            audit("log-events-mobile")
            page.screenshot(path=str(REPORTS / "cloudwatch-logs-events-mobile.png"), full_page=True)
            # A data table may scroll within its own container. Verify that the
            # message remains readable rather than shrinking to a few letters,
            # and that actual horizontal navigation exposes the full column.
            message_cell=page.get_by_role("cell",name="<script>dummy markup remains text</script>",exact=True)
            assert message_cell.bounding_box()["width"]>=300
            message_cell.scroll_into_view_if_needed()
            assert_reflow(page)
            box=message_cell.bounding_box()
            assert box["x"]>=0 and box["x"]+box["width"]<=390, box
            page.screenshot(path=str(REPORTS / "cloudwatch-logs-events-mobile-scrolled.png"),full_page=True)
            page.set_viewport_size({"width": 1440, "height": 1000})
            # Leaving the view takes its location along.
            crumbs.get_by_role("link", name="CloudWatch", exact=True).click()
            expect(page.get_by_role("heading", name=re.compile("^Log events"))).to_have_count(0)
            expect(crumbs.get_by_text("/aws/console-example", exact=True)).to_have_count(0)
            open_logs()
            location()
            page.get_by_role("link", name="/aws/console-example", exact=True).click()
            page.get_by_role("button", name="Delete log group", exact=True).click()
            page.get_by_label("Enter the log group name to confirm", exact=True).fill("/aws/console-example")
            page.get_by_role("button", name="Delete", exact=True).click()
            expect(page.get_by_role("heading", name=re.compile(r"^Log groups"))).to_be_visible()
            assert logs.describe_log_groups()["logGroups"] == []
            assert errors == [], errors
            assert outside == [], outside
            (REPORTS/"cloudwatch-logs-a11y.json").write_text(json.dumps({"tool":provenance,"screens":audits},indent=2)+"\n")
        finally:
            browser.close()
    print("CloudWatch Logs actual console/SDK shared-state/reflow/local-only contract PASS")


if __name__ == "__main__":
    run()
