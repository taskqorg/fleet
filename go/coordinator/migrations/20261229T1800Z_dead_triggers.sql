-- Schedule cleanup (FLT-143, CLEAN): 75 switched-off triggers go, once, by id. Read on 29 December 2026; the list with
-- the reason for each was shown to the owner before this file was merged. A trigger that someone switched on again in
-- the meantime stays (NOT enabled). Their past runs stay in History; trigger_log and trigger_revision keep their rows.
SELECT migration_save_changes('trigger');
-- 57 on an archived conversation: an archived conversation cannot be woken.
DELETE FROM trigger WHERE NOT enabled AND id IN (
 '0291f2d9-b9c5-4b67-ba5d-db63eae91845', '0c2ac091-1e98-4c53-90be-b8d6d2d04537', '1acb6ec9-f146-4be7-8e7a-fba2941d24a3',
 '2bd1492c-a478-4d53-b387-a1d9c8a7f804', '2bd25236-89f0-41b7-9157-1e45dcacd527', '311e3031-dd71-4ab1-b318-4bc221887fdc',
 '35253c08-de2c-441d-8a1d-7e6463066e65', '3997f833-f5ca-4bfd-a51e-7a172b44ef82', '3c824ec5-a7eb-48bc-8a87-7530d458a587',
 '40b30ae2-e667-4107-9819-3c8b35a50624', '51a93ca2-bc0e-4e7e-9c49-80a2091ad714', '52f99a01-0e2c-45af-b1b1-5698d9858038',
 '57f9a988-4f68-43b7-8ce7-829cc9adb05d', '5c75dc4e-bcfa-4676-95f8-0ade044d229d', '5c9332e0-0c36-4e18-a594-6c46ec26fb0d',
 '5ca8c9bb-452d-488f-88d9-9f99626035b0', '5fa36e94-62a0-4d2e-9c87-4cedb65a1466', '6b11133c-06c0-4974-a3cb-50ba22033aaf',
 '6d8e948e-8ae0-46fc-9f80-b77f83bc6ea6', '700de19b-9db7-4aa5-ac41-435ff37b6732', '7189cdb3-feff-4fa3-9bb2-4c5b6d0bb05c',
 '72d3b16e-38b3-4135-8ea3-0fd3b4803229', '74db9de9-fb64-4ee9-a4f5-91258a08c951', '784af901-0f3d-4384-ac7b-a3fe42e380ee',
 '7f3d52eb-b95a-4af6-acc4-7cafe91f9a31', '82855639-87da-4afb-b8cb-68625a292954', '95d43b22-216b-4caa-a45b-d91c137b5f80',
 '96a80c38-72be-4b1e-9269-c66e6d06962a', '97c66711-d81c-454a-9264-ec56bc33da5f', 'a01e9994-5189-4816-9409-1c65c3e9b750',
 'a0af061c-93ff-461c-af8a-0370a8590a4e', 'a69146bc-3c1b-4d79-8e4b-162a567de2d9', 'a737be7b-a664-45ed-a78b-99a119121f4d',
 'aaa461d3-ebdf-44e7-8577-c3bce5c51338', 'ab6cf543-ae9d-4770-b06e-25b6a51d5c58', 'b3a1c7e2-4d5f-4e60-8a19-6c2d9f0e7a31',
 'b64cc87b-cb3c-4e37-ab36-0fa328dba9c4', 'b90686f1-91b2-4fba-9711-10a7fb44dfec', 'bd52e31c-aef9-4ab0-b98b-2cd376ae7d78',
 'c3a50dcc-562d-4ae8-b3cd-0371bdbfd65b', 'c80616dc-1aeb-49a7-a63d-238fa8d03093', 'c81ce452-1681-4c09-ad04-561f66e5614b',
 'c8777e6e-bb5f-47bc-83d3-e3c034b20cbc', 'cb071db1-b787-4b53-8621-4315ba5079fa', 'cc934503-78d6-496e-ad8f-b599321e6a88',
 'ce9b832b-913d-4ccc-be95-fb563a43c3f4', 'd37c52e8-5d5e-4771-a1c8-afcc25e6d27c', 'd99fe7e5-285e-4f6d-9640-59c231b022c7',
 'dfce637d-5cee-4ee3-8d30-45e09bd080c9', 'e4bcbb08-0325-4442-a531-29acd597094e', 'e628aded-81f4-4562-9b6d-fe675f3777dc',
 'e6d77b74-cebc-4bf8-8dc6-00c5c41db964', 'e91dbb11-7b0a-4bcc-b222-ece3744710a1', 'e9b01a76-4fac-4dd7-9a96-258ac1048e64',
 'ec3eb6dd-b264-4402-8cca-129ca81cb866', 'f240b807-4755-44f8-bded-ea0d1539bc19', 'fd3b88c2-c34c-4a20-b132-5c8b296ad519');
-- 18 set for one task, Problem or pull request that is finished (each checked on 29 December 2026).
DELETE FROM trigger WHERE NOT enabled AND id IN (
 '09f3fb51-6dec-42a1-8d77-357d035c3f79', '369f305b-f429-4ddb-bdae-139fb96db479', '7a18ab73-eefb-4087-b23e-c0b0af0d1c0a',
 '8175baff-8827-4375-9ca7-abd5ff5b2915', '8e4d930b-11d1-4ec6-8f04-26a6a2332882', '9d433fe2-84bb-4f71-96b4-80712bdc2510',
 'a53b259f-e9eb-401e-a959-28ece472e71a', 'a931813a-ce1a-4a7f-b4c7-2d442ef21bc1', 'b198f4c3-1b3d-46be-8153-fd833a8e7c41',
 'b51dfab4-afe4-44c6-8abb-9f21d7292aed', 'c2a0c64b-3f2a-4554-b15a-27234c19f885', 'c65e91d1-7726-4c0f-9f27-19139edc9978',
 'c96f63ae-82fa-43ac-91e7-4e3eac5ec434', 'cee68f00-c77b-418c-84c8-1ab7084b6f27', 'd6c92fad-901e-49d7-9d03-42082b16bf1a',
 'dde8ce9a-4eed-4ccd-97c7-94c196b3d5d9', 'fe120640-c1ce-40d2-bfe6-434a09d65e44', 'ff161ddc-fae8-4cdd-b0a5-10deb41a1ce2');
