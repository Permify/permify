Öneri: Önerilen Çözümler (sırasıyla)

  Altı katman öneriyorum. 1–3 asıl düzeltme, 4–6 ise ek savunma katmanı.

  ---

  1. Her iki motorda da depth (derinlik) sınırı uygulamak

  Bu, Check'in zaten yaptığı şeyin aynısı.

  - PermissionExpandRequestMetadata mesajına int32 depth alanı eklenir. Check ve LookupSubject'teki gibi gte = 3 kuralı olur. Ardından
    protobuf kodu yeniden üretilir.
  - Her özyinelemeli (recursive) çağrıda kalan derinlik bir azaltılarak aktarılır. engine.expand ve engine.SubjectFilter her seferinde
    zaten yeni bir request oluşturuyor, azaltma orada yapılır. Derinlik sıfırın altına düşünce ERROR_CODE_DEPTH_NOT_ENOUGH döndürülür.
  - LookupSubject için bu, dokümante edilmiş ama hiç okunmayan depth alanını nihayet çalışır hale getirir.
  - İstemci 0 gönderirse Check'teki varsayılan değer kullanılır.

  2. Mevcut yol üzerinde döngü tespiti

  Burada global bir "ziyaret edildi" kümesi değil, yalnızca o anki yol kullanılır.

  - Kökten mevcut düğüme kadar olan yoldaki (type, id, relation) düğümleri takip edilir. Bir düğüm zaten yoldaysa boş sonuç döndürülür.
    Expand için bunun yerine "döngü" olarak işaretlenmiş bir yaprak (leaf) döndürülebilir.
  - Global visited set neden kullanılmamalı? Ticket'a göre döngü içermeyen ortak bir alt ağaç (shared subtree) yine de tam olarak
    genişletilmeli, global küme bunu bozar. Daha kötüsü, LookupSubject'te bir dal, başka bir dalın daha önce ziyaret ettiği düğüm için
    boş cevap alır. Bu da intersection ve exclusion işlemlerinde yanlış sonuç üretir.

  3. İstek başına toplam iş sınırı (work budget)

  Derinlik sınırı ve yol kontrolü tek başına yoğun graflarda hâlâ üstel (exponential) büyür. Örneğin derinlik 50 ve her seviyede 2
  dallanma yaklaşık 2⁵⁰ düğüm demektir. Tamamen birbirine bağlı bir grupta da n! kadar basit yol vardır.

  - İstek başına bir sayaç tutulur (atomic.Int64, ziyaret edilen düğüm sayısı). Sınır aşılınca istek düzgün bir hatayla sonlandırılır.
  - Ticket'taki "her seviyede iki veya daha fazla üyesi olan kayıtlı döngü" senaryosunda belleği gerçekten sınırlı tutan şey budur.
  - Sınır sunucu konfigürasyonundan ayarlanabilir olmalı.

  4. İptalin (cancel) işi gerçekten durdurması

  - expandDirectRelation, subjectFilterDirectRelation, computed-userset ve TTU yollarının başında ctx.Err() kontrol edilir.
    expandOperation içinde de her go fn(...) çağrısından önce kontrol edilir. Şu an context iptal edilse bile önceden başlatılmış
    goroutine'ler çalışmaya devam ediyor.
  - Memory DataReader, iterasyondan önce ve iterasyon sırasında ctx.Err() kontrol eder. Şu an context'i tamamen yok sayıyor (_
    context.Context).
  - İsteğe bağlı olarak sunucu tarafında istek başına bir deadline (zaman aşımı) eklenebilir. Şu an gRPC ve gateway için böyle bir
    sınır yok.

  5. Permission isteklerinde contextual tuple doğrulaması

  - PermissionServer içinde Check, Expand, LookupEntity, LookupSubject ve SubjectPermission için request.Context.Tuples üzerinde
    ValidateTuple çalıştırılır.
  - Maliyeti düşük. Repro #1 ve #3'ü (kendine işaret eden tuple) anında reddeder ve permission isteklerini write API ile aynı kurallara
    bağlar.
  - Ancak tek başına yeterli değil: a1 ↔ b1 gibi iki düğümlü döngüleri (repro #2) engellemez, çünkü write API bunları zaten kabul
    ediyor.

  6. (İsteğe bağlı) LookupSubject'te istek başına memoization

  - Sonuç, hangi yoldan gelindiğinden bağımsız bir ID kümesidir. Bu yüzden her düğümün sonucunu istek boyunca önbelleğe almak
    (singleflight tarzı) doğrudur. Üstel durumu kabaca düğüm başına tek hesaplamaya indirir.
  - Dikkat: Deadlock riski var. Paralel çalışan iki dal, her biri diğerinin hesaplamakta olduğu düğümü beklerse ikisi de sonsuza kadar
    kilitlenir. Bu yüzden 1–3 yapıldıktan sonra ele alınacak bir optimizasyon olarak düşünülmeli.

  ---

  Eklenecek Testler

  Bunlar ticket'taki kabul kriterleriyle birebir örtüşüyor:

  - Üç repro isteği, memory ve Postgres backend'lerinde, çökme yerine hatayla bitmeli
  - İki contextual tuple'dan oluşan 2 düğümlü döngü
  - Her seviyede 2+ üyeli kayıtlı döngü, iş sınırı içinde bitmeli
  - Döngü içermeyen elmas (diamond) veya ortak alt ağaç tam olarak genişletilmeli. Bu, aşırı budamaya (over-pruning) karşı koruma
    sağlar.
  - İptal testi: goroutine sayısının başlangıç seviyesine döndüğü doğrulanmalı (ör. goleak ile)

  ---

  Önerilen başlangıç: 1, 2 ve 4'ü önce Expand için uygulamak. Daha küçük bir motor olduğu için yaklaşımı orada netleştirip sonra
  subject filter'a taşımak daha kolay olur.