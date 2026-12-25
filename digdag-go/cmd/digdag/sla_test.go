package main

import "testing"

func TestLocalSLAAndInlineCall(t *testing.T) {
	t.Chdir(project(t))
	write(t, "child.dig", `sla: {duration: '00:00', fail: true, sh>: touch wrong}
+called: {sh>: echo called >> trace}
`)
	write(t, "job.dig", `sla:
  duration: 00:00:00
  fail: true
  +send: {notify>: 'late ${session_date}'}
  +mark: {sh>: 'echo "$task_name" >> sla'}
+call: {call>: child}
+done: {sh>: echo done >> trace}
`)
	args := []string{"job", "-t", "2016-01-01", "--max-task-threads", "1"}
	for range 2 {
		invoke(t, "+job^sla^fail: SLA violation", args...)
	}
	expectFile(t, "trace", "called\ndone\n")
	expectFile(t, "sla", "+job^sla+mark\n")
	invoke(t, "SLA violation", append(args, "--rerun")...)
	expectFile(t, "trace", "called\ndone\ncalled\ndone\n")
	expectFile(t, "sla", "+job^sla+mark\n+job^sla+mark\n")
	expectMissing(t, "wrong")
}

func TestInvalidSLAAndDeliveryBeforeEffects(t *testing.T) {
	t.Chdir(project(t))
	for _, tc := range []struct{ spec, want string }{
		{"[]", "mapping"}, {"{}", "exactly one"}, {"{time: '01:00', duration: '01:00'}", "exactly one"},
		{"{time: '24:01'}", "HH:MM"}, {"{duration: '1m'}", "HH:MM"}, {"{duration: '-1:00'}", "HH:MM"},
		{"{duration: '2562047:47:17'}", "HH:MM"}, {"{duration: '00:60'}", "HH:MM"},
		{"{time: '00:00', fail: maybe}", "true or false"}, {"{time: '00:00', +bad: {missing>: hi}}", "unsupported operator"},
	} {
		write(t, "job.dig", "+first: {sh>: touch wrong}\nsla: "+tc.spec+"\n")
		invoke(t, tc.want, "job")
	}
	write(t, "job.dig", "+first: {sh>: touch wrong}\n+note: {notify>: hello}\n")
	invoke(t, "numeric loopback", "job", "-Xnotification.type=http", "-Xnotification.http.url=http://example.invalid/private")
	invoke(t, "POST or PUT", "job", "-Xnotification.http.method=DELETE")
	expectMissing(t, "wrong")
	expectMissing(t, ".digdag")
}
