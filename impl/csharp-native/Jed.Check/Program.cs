using Jed;

try
{
    if (args is ["performance-ready"]) { await PerformanceDiagnostics.Ready(); return 0; }
    if (args is ["performance", var performanceInput]) { await PerformanceDiagnostics.Run(performanceInput); return 0; }
    if (args is ["stress", var stressInput, var stressStorage]) { await StressRunner.Run(stressInput, stressStorage); return 0; }
    if (args is ["integrity", var integrityRoot]) { await IntegrityTests.Run(integrityRoot); return 0; }
    if (args is ["catalogs", var catalogRoot]) { await StorageTests.Catalogs(Path.Combine(catalogRoot, "spec/fileformat/fixtures")); return 0; }
    if (args is ["native-api"]) { await NativeApiTests.Run(); return 0; }
    if (args is ["host-functions"]) { await HostFunctionTests.Run(); return 0; }
    if (args is ["change-notifications"]) { await ChangeNotificationTests.Run(); return 0; }
    if (args is ["host-unavailable"]) { await HostUnavailableTests.Run(); return 0; }
    if (args is ["incremental-reclaim"]) { await IncrementalReclaimTests.Run(); return 0; }
    if (args is ["packed-overwrite"]) { StorageLeafOverwriteTests.Run(); return 0; }
    if (args is ["storage-v53", var storageRoot]) { await StorageV53Tests.Run(storageRoot); return 0; }
    if (args is ["query-optimization"]) { await QueryOptimizationTests.Run(); await StorageScanTests.Run(); await MeterAttemptTests.Run(); LikeTests.Run(); return 0; }
    if (args is ["environment-host", var environmentRoot]) { await EnvironmentHostTests.Run(environmentRoot); return 0; }
    if (args.Length >= 3 && args[0] == "process-actor") return await ProcessActor.Run(args.Skip(1).ToArray());
    if (args is ["test", var root])
    {
        await HostTests.Run();
        await SessionCapabilityTests.Run();
        await ParameterHostTests.Run();
        await NativeApiTests.Run();
        await QueryOptimizationTests.Run();
        await StorageScanTests.Run();
        await MeterAttemptTests.Run();
        LikeTests.Run();
        await EnvironmentHostTests.Run(root);
        await HostFunctionTests.Run();
        await ChangeNotificationTests.Run();
        await HostUnavailableTests.Run();
        await DatabaseTests.Run();
        StorageLeafOverwriteTests.Run();
        DecimalTests.Run();
        EncodingTests.Run(root);
        await MemoryTests.Run(root);
        await StatisticsTests.Run(root);
        await GinTests.Run(root);
        await GistTests.Run(root);
        CollationTests.Run(root);
        await CollationTests.Host(root);
        RegexTests.Run(root);
        TemporalTests.Run(root);
        TimeZoneTests.Run(root);
        await IndexDependencyTests.Run(root);
        await OpenStorageTests.Run(root);
        await StorageTests.Run(root);
        await StorageLargeValuesTests.Run(root);
        await HarnessTests.Run();
        await PageWireTests.Run(root);
        await FileCoordinationTests.Run();
        await PageClientTests.Run();
        await PageOwnerTests.Run();
        await DatabaseFileTests.Run();
        await IncrementalReclaimTests.Run();
        await CredentialChangeTests.Run(root);
        await RekeyTests.Run(root);
        await DatabaseImageTests.Run(root);
        await DatabaseCompactTests.Run(root);
        await DatabaseBackupTests.Run(root);
        await DatabaseDomainCommitTests.Run(root);
        await SimulationHostTests.Run();
        await StorageShapeTests.Run(root);
        await ScratchTests.Run();
        await SpillOperatorTests.Run();
        await SqlSpillTests.Run();
        CryptoTests.Run(root);
        ScalarBytesTests.Run();
        FloatTests.Run();
        await UuidTests.Run(root);
        StorageCryptoTests.Run(root);
        await StorageCryptoTests.Recovery(root);
        await Corpus.Run(Path.Combine(root, "spec/conformance/suites/query/scalar_foundations.test"));
    }
    else if (args is ["service-interop", var peerExecutable])
    {
        await FileInteropTests.Run(peerExecutable);
    }
    else if (args is ["spill-operators"]) { await SpillOperatorTests.Run(); await SqlSpillTests.Run(); }
    else if (args is ["inspect", var inspectPath]) await QueryInspect.Run(inspectPath);
    else if (args is ["simulation", var simulationPath]) await SimulationRunner.Run(simulationPath);
    else if (args is ["simulation-host"]) await SimulationHostTests.Run();
    else if (args is ["rekey", var rekeyRoot]) await RekeyTests.Run(rekeyRoot);
    else if (args is ["maintenance", var maintenanceRoot])
    {
        await CredentialChangeTests.Run(maintenanceRoot);
        await RekeyTests.Run(maintenanceRoot);
        await DatabaseImageTests.Run(maintenanceRoot);
        await DatabaseCompactTests.Run(maintenanceRoot);
        await DatabaseBackupTests.Run(maintenanceRoot);
        await DatabaseDomainCommitTests.Run(maintenanceRoot);
        await StorageShapeTests.Run(maintenanceRoot);
        await ScratchTests.Run();
    }
    else if (args is ["page-service", var serviceRoot])
    {
        await PageWireTests.Run(serviceRoot);
        await FileCoordinationTests.Run();
        await PageClientTests.Run();
        await PageOwnerTests.Run();
        await DatabaseFileTests.Run();
        await IncrementalReclaimTests.Run();
    }
    else if (args is ["encoding", var encodingRoot])
    {
        EncodingTests.Run(encodingRoot);
        await MemoryTests.Run(encodingRoot);
        await StatisticsTests.Run(encodingRoot);
        await GinTests.Run(encodingRoot);
        await GistTests.Run(encodingRoot);
        CollationTests.Run(encodingRoot);
        RegexTests.Run(encodingRoot);
        TemporalTests.Run(encodingRoot);
        TimeZoneTests.Run(encodingRoot);
        await IndexDependencyTests.Run(encodingRoot);
        await OpenStorageTests.Run(encodingRoot);
    }
    else if (args is ["crypto", var cryptoRoot])
    {
        CryptoTests.Run(cryptoRoot);
        StorageCryptoTests.Run(cryptoRoot);
        await StorageCryptoTests.Recovery(cryptoRoot);
    }
    else if (args is ["simulation-image", var imagePath, var imageKey])
        await SimulationImageDump.Run(imagePath, int.Parse(imageKey, System.Globalization.CultureInfo.InvariantCulture));
    else if (args.Length > 1 && args[0] is "corpus" or "corpus-file" or "corpus-encrypted")
    {
        var failures = 0; var records = 0; var skipped = 0;
        var transcript = new List<string>();
        var encrypted = args[0] == "corpus-encrypted";
        var transcriptPath = System.Environment.GetEnvironmentVariable("JED_CONFORMANCE_TRANSCRIPT");
        if (encrypted && string.IsNullOrEmpty(transcriptPath)) throw new ArgumentException("encrypted corpus requires JED_CONFORMANCE_TRANSCRIPT for independent comparison");
        foreach (var file in args.Skip(1))
        {
            try
            {
                static string Flat(string value) => value.Replace("\\", "\\\\").Replace("\n", "\\n").Replace("\t", "\\t");
                var relative = file.Replace('\\', '/');
                var marker = relative.LastIndexOf("/suites/", StringComparison.Ordinal);
                if (marker >= 0) relative = relative[(marker + 8)..];
                void Capture(string kind, string sql, string actual) => transcript.Add(relative + "\t" + kind + "\t" + Flat(sql) + "\t" + Flat(actual));
                var count = await Corpus.Run(file, args[0] != "corpus", encrypted ? Capture : null);
                records += count; if (count == 0) skipped++;
            }
            catch (Exception error) { Console.Error.WriteLine(error.Message); failures++; }
        }
        if (encrypted)
        {
            await File.WriteAllLinesAsync(transcriptPath!, transcript);
            Console.WriteLine($"Encrypted cost/EXPLAIN transcript: {transcriptPath}; independent comparison remains required");
        }
        Console.WriteLine($"{args.Length - 1} selected files, {records} records in passing files, {failures} failed files, {skipped} declared mode exclusions; no full-parity claim");
        if (failures > 0) return 1;
    }
    else
    {
        Console.Error.WriteLine("usage: Jed.Check test <repository> | crypto <repository> | encoding <repository> | maintenance <repository> | page-service <repository> | service-interop <peer-actor> | corpus <file>...");
        return 2;
    }
    return 0;
}
catch (Exception error)
{
    Console.Error.WriteLine(error);
    return 1;
}
