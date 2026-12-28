import unittest
from unittest.mock import AsyncMock, patch
from uuid import uuid4

from onec_form import AgentLaunch, FormError, KeyboardForm, ValueListForm, _command


class FormTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.agent = AgentLaunch("session", "request", 12)
        self.status = dict(success=True, transport="rdp_dvc", link="online",
                           can_dispatch=True, transport_contact={"state": "fresh"},
                           session_count=1, instances=[dict(fresh=True, registered_at=1)],
                           database_id="db", channel="test")
        self.answers = []
        self.sent = []
        self.verify = AsyncMock(return_value=True)
        self.form = ValueListForm(self.call, self.verify, channel="test",
                                  database_id="db", registered_at=1)
        sleeper = patch("onec_form.asyncio.sleep", new_callable=AsyncMock)
        sleeper.start()
        self.addCleanup(sleeper.stop)

    async def call(self, name, args):
        if name == "get_channel_status":
            return self.status
        self.assertEqual(name, "execute_code_operation")
        self.assertEqual(args["execution_context"], "client")
        self.sent.append(args)
        data = self.answers.pop(0)
        if isinstance(data, dict):
            return data
        return dict(success=True, result_available=True, status="succeeded",
                    result=dict(success=True, data=data))

    async def test_full_sequence_with_separate_readback(self):
        for action, state in (("open", "000"), ("select", "100"), ("check", "110"),
                              ("fill", "111"), ("close", "closed")):
            self.answers.extend(["opened" if action == "open" else "applied", state])
            self.assertEqual(await self.form.apply(action), state)
            self.assertEqual(self.form.last_mutation, self.sent[-2]["request_id"])
            self.assertEqual(self.sent[-1]["code"], _command(self.form.key, "inspect"))
        self.assertEqual(self.verify.await_count, 10)
        self.assertEqual(len({s["request_id"] for s in self.sent}), 10)
        self.assertTrue(all(self.form.key.hex in s["code"] for s in self.sent))

    async def test_choice_uses_editor_and_requires_automatic_mark(self):
        for action, start, end in (("begin_edit", "100", "edit-100"),
                                   ("end_unchanged", "edit-100", "100"),
                                   ("choose", "edit-100", "edit-101"),
                                   ("end_edit", "edit-101", "111")):
            self.answers.extend(["applied", end])
            self.assertEqual(await self.form.apply(action), end)
            code = self.sent[-2]["code"]
            self.assertIn(f'Если Состояние114 = "{start}" Тогда', code)
            self.assertNotIn("Вторая114.Пометка =", code)
            self.assertNotIn('Вторая114.Значение = "Проверено 114";', code)
            self.assertEqual(self.sent[-1]["code"], _command(self.form.key, "inspect"))
        choice = _command(self.form.key, "choose")
        self.assertIn("Подбор114.ВладелецФормы = Значение114", choice)
        self.assertIn('ОповеститьОВыборе("Проверено 114")', choice)
        self.assertIn("Значение114.ТекстРедактирования = Вторая114.Значение", choice)

    async def test_editor_mismatch_or_missing_handler_never_replayed(self):
        for action, after in (("begin_edit", "100"), ("choose", "111"),
                              ("end_edit", "101"), ("end_edit", "edit-101"),
                              ("end_unchanged", "110")):
            self.answers.extend(["applied", after])
            with self.assertRaises(FormError):
                await self.form.apply(action)
        self.assertEqual(len(self.sent), 10)

    async def test_reject_stale_duplicate_or_changed_route(self):
        original = self.status
        for changes in (dict(link="offline"), dict(can_dispatch=False), dict(channel="other"),
                        dict(session_count=2), dict(database_id="other"), dict(transport="http"),
                        dict(instances=[dict(fresh=True, registered_at=2)]),
                        dict(instances=[dict(fresh=False, registered_at=1)])):
            self.status = {**original, **changes}
            with self.assertRaises(FormError):
                await self.form.apply("select")
        self.assertFalse(self.sent)

    async def test_fail_closed(self):
        for value in (False, None):
            self.verify.return_value = value
            with self.assertRaises(FormError):
                await self.form.apply("fill")
        self.assertFalse(self.sent)

    async def test_unknown_result_never_replays_mutation(self):
        self.answers = [dict(success=True, status="running")]
        with self.assertRaises(FormError):
            await self.form.apply("check")
        self.assertEqual(len(self.sent), 1)
        self.assertEqual(self.form.last_mutation, self.sent[0]["request_id"])

    async def test_refusal_or_wrong_readback(self):
        self.answers = ["refused", "applied", "100"]
        for _ in range(2):
            with self.assertRaises(FormError):
                await self.form.apply("fill")
        self.assertEqual(len(self.sent), 3)

    async def test_no_external_text_or_targets(self):
        for action in ("save", "inspect", "launch", 'fill";'):
            with self.assertRaises(ValueError):
                await self.form.apply(action)
        with self.assertRaises(ValueError):
            _command(str(uuid4()), "fill")
        self.assertFalse(self.sent)

    async def test_caption_is_bound_to_the_batch(self):
        form = KeyboardForm(self.call, AsyncMock(), self.agent, lambda: True,
                            channel="test", database_id="db", registered_at=1)
        form._verify = self.verify
        form.batch_id = '";'
        with self.assertRaises(FormError):
            await form.reset_caption()
        self.assertFalse(self.sent)
        form.batch_id = "018fe53c-1179-7b81-821c-95eeebbbaba9"
        self.answers = ["changed"]
        with self.assertRaisesRegex(FormError, "caption changed"):
            await form.reset_caption()
        code = self.sent[0]["code"]
        self.assertIn(f'УстановитьЗаголовокКлиентскогоПриложения("{form._caption}")', code)
        self.assertIn(f'ПолучитьЗаголовокКлиентскогоПриложения() = "{form._caption}"', code)
        self.assertIn(f'Toolkit114-{form.batch_id}-3', code)

    async def test_unconfirmed_batch_never_finishes_row_or_replays(self):
        uid = "018fe53c-1179-7b81-821c-95eeebbbaba9"
        receipt = dict(success=True, verified=True, state="succeeded", request_id=uid,
                       action="type_test_digits")
        for mismatch in (dict(state="unknown"), dict(verified=False),
                         dict(request_id="different"), dict(action="fill_test_field")):
            with self.subTest(mismatch=mismatch):
                agent = AsyncMock(return_value={**receipt, **mismatch})
                form = KeyboardForm(self.call, agent, self.agent, lambda: True,
                                    channel="test", database_id="db", registered_at=1)
                form._verify = self.verify
                self.sent.clear()
                self.answers = ["armed", "matched", "reset"]
                with self.assertRaisesRegex(FormError, "keyboard effect unconfirmed"):
                    await form.type_sample(uid)
                with self.assertRaises(FormError):
                    await form.type_sample(uid)
                agent.assert_awaited_once()
                self.assertEqual(len(self.sent), 3)
                self.assertFalse(any("ЗакончитьРедактированиеСтроки" in req["code"]
                                     for req in self.sent))

    async def test_editor_refusal_sends_no_keys(self):
        agent = AsyncMock()
        form = KeyboardForm(self.call, agent, self.agent, lambda: True,
                            channel="test", database_id="db", registered_at=1)
        form._verify = self.verify
        self.answers = ["refused", "reset"]
        with self.assertRaisesRegex(FormError, "editor unavailable"):
            await form.type_sample("018fe53c-1179-7b81-821c-95eeebbbaba9")
        agent.assert_not_awaited()

    async def test_one_batch_one_editor_read(self):
        uid = "018fe53c-1179-7b81-821c-95eeebbbaba9"
        packets = []
        async def agent(tool, args):
            self.assertEqual(tool, "rdp_type_test_digits")
            packets.append(args)
            return dict(success=True, verified=True, state="succeeded",
                        request_id=uid, action="type_test_digits")
        for answer in ("matched", "refused"):
            form = KeyboardForm(self.call, agent, self.agent, lambda: True,
                                channel="test", database_id="db", registered_at=1)
            form._verify = self.verify
            self.sent.clear()
            self.answers = ["armed", answer]
            if answer == "matched":
                self.answers.extend(["finished", "marked"])
            self.answers.append("reset")
            if answer == "matched":
                self.assertEqual(await form.type_sample(uid), "marked")
            else:
                with self.assertRaises(FormError):
                    await form.type_sample(uid)
            with self.assertRaises(FormError):
                await form.type_sample(uid)
            self.assertEqual(self.sent[1]["code"].count("ТекстРедактирования"), 1)
            self.assertIn(f'ПолучитьЗаголовокКлиентскогоПриложения() = "{form._caption}"', self.sent[0]["code"])
            self.assertNotIn("Вторая114.Пометка = Истина", self.sent[1]["code"])
            self.assertIn(f'УстановитьЗаголовокКлиентскогоПриложения("{form._caption}")', self.sent[-1]["code"])
        self.assertEqual(len(packets), 2)
        self.assertEqual(set(packets[0]), {"request_id","session","launch_id","target","expected"})

    async def test_agent_binding(self):
        agent = dict(success=True, sessions=[dict(session="session", state="online",
                                                   tools=["rdp_ensure_toolkit"])])
        task = dict(success=True, request_id="request", action="ensure_toolkit",
                    state="running", toolkit="ready", execution=dict(process=dict(pid=12)))
        for change in (dict(request_id="other"), dict(action="start_1c"), dict(state="exited"),
                       dict(toolkit="absent"), dict(execution=dict(process=dict(pid=13)))):
            with self.assertRaises(FormError):
                await self.agent.verify(AsyncMock(side_effect=[agent, {**task, **change}]), lambda: True)
        with self.assertRaises(FormError):
            await self.agent.verify(AsyncMock(side_effect=[agent, task]), lambda: False)
        self.assertTrue(await self.agent.verify(AsyncMock(side_effect=[agent, task]), lambda: True))


if __name__ == "__main__":
    unittest.main()
