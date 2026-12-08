package memory

import (
	"context"
	"fmt"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/Permify/permify/internal/storage/memory/migrations"
	"github.com/Permify/permify/pkg/attribute"
	"github.com/Permify/permify/pkg/database"
	"github.com/Permify/permify/pkg/database/memory"
	base "github.com/Permify/permify/pkg/pb/base/v1"
	"github.com/Permify/permify/pkg/tuple"
)

var _ = Describe("DataReader", func() {
	var db *memory.Memory

	var dataWriter *DataWriter
	var dataReader *DataReader

	BeforeEach(func() {
		database, err := memory.New(migrations.Schema)
		Expect(err).ShouldNot(HaveOccurred())
		db = database

		dataWriter = NewDataWriter(db)
		dataReader = NewDataReader(db)
	})

	AfterEach(func() {
		err := db.Close()
		Expect(err).ShouldNot(HaveOccurred())
	})

	Context("Query Relationships", func() {
		It("should write relationships and query relationships correctly", func() {
			ctx := context.Background()

			tup1, err := tuple.Tuple("organization:organization-1#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup2, err := tuple.Tuple("organization:organization-2#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tuples1 := database.NewTupleCollection([]*base.Tuple{
				tup1,
				tup2,
			}...)

			_, err = dataWriter.Write(ctx, "t1", tuples1, database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			tup3, err := tuple.Tuple("organization:organization-1#admin@user:user-2")
			Expect(err).ShouldNot(HaveOccurred())

			tuples2 := database.NewTupleCollection([]*base.Tuple{
				tup3,
			}...)

			_, err = dataWriter.Write(ctx, "t1", tuples2, database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			it1, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, "", database.NewCursorPagination())
			Expect(err).ShouldNot(HaveOccurred())

			Expect(it1.HasNext()).Should(Equal(true))
			Expect(it1.GetNext()).Should(Equal(tup1))
			Expect(it1.HasNext()).Should(Equal(true))
			Expect(it1.GetNext()).Should(Equal(tup3))
		})
	})

	Context("Read Relationships", func() {
		It("should write relationships and read relationships correctly", func() {
			ctx := context.Background()

			tup1, err := tuple.Tuple("organization:organization-1#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup2, err := tuple.Tuple("organization:organization-2#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup3, err := tuple.Tuple("organization:organization-1#admin@user:user-2")
			Expect(err).ShouldNot(HaveOccurred())

			tup4, err := tuple.Tuple("organization:organization-1#admin@user:user-3")
			Expect(err).ShouldNot(HaveOccurred())

			tup5, err := tuple.Tuple("organization:organization-1#admin@user:user-4")
			Expect(err).ShouldNot(HaveOccurred())

			tup6, err := tuple.Tuple("organization:organization-1#admin@user:user-5")
			Expect(err).ShouldNot(HaveOccurred())

			tuples1 := database.NewTupleCollection([]*base.Tuple{
				tup1,
				tup2,
				tup3,
				tup4,
				tup5,
				tup6,
			}...)

			token1, err := dataWriter.Write(ctx, "t1", tuples1, database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			col1, ct1, err := dataReader.ReadRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token1.String(), database.NewPagination(database.Size(2), database.Token("")))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col1.GetTuples())).Should(Equal(2))

			col2, ct2, err := dataReader.ReadRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token1.String(), database.NewPagination(database.Size(3), database.Token(ct1.String())))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col2.GetTuples())).Should(Equal(3))
			Expect(ct2.String()).Should(Equal(""))

			token3, err := dataWriter.Delete(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
				Relation: "",
				Subject: &base.SubjectFilter{
					Type: "user",
					Ids:  []string{"user-5"},
				},
			}, &base.AttributeFilter{})
			Expect(err).ShouldNot(HaveOccurred())

			col3, ct3, err := dataReader.ReadRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token3.String(), database.NewPagination(database.Size(4), database.Token("")))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col3.GetTuples())).Should(Equal(4))
			Expect(ct3.String()).Should(Equal(""))
		})
	})

	Context("Query Single Attribute", func() {
		It("should write attributes and query single attributes correctly", func() {
			ctx := context.Background()

			attr1, err := attribute.Attribute("organization:organization-1$public|boolean:true")
			Expect(err).ShouldNot(HaveOccurred())

			attr2, err := attribute.Attribute("organization:organization-2$public|boolean:false")
			Expect(err).ShouldNot(HaveOccurred())

			attributes := database.NewAttributeCollection([]*base.Attribute{
				attr1,
				attr2,
			}...)

			token1, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(), attributes)
			Expect(err).ShouldNot(HaveOccurred())

			attribute1, err := dataReader.QuerySingleAttribute(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
				Attributes: []string{"public"},
			}, token1.String())
			Expect(err).ShouldNot(HaveOccurred())

			Expect(attr1).Should(Equal(attribute1))

			token2, err := dataWriter.Delete(ctx, "t1",
				&base.TupleFilter{},
				&base.AttributeFilter{
					Entity: &base.EntityFilter{
						Type: "organization",
						Ids:  []string{"organization-1"},
					},
					Attributes: []string{"public"},
				})
			Expect(err).ShouldNot(HaveOccurred())

			attribute2, err := dataReader.QuerySingleAttribute(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
				Attributes: []string{"public"},
			}, token2.String())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(attribute2).Should(BeNil())
		})
	})

	Context("Query Attributes", func() {
		It("should write attributes and query attributes correctly", func() {
			ctx := context.Background()

			attr1, err := attribute.Attribute("organization:organization-2$public|boolean:true")
			Expect(err).ShouldNot(HaveOccurred())

			attr2, err := attribute.Attribute("organization:organization-1$ip_addresses|string[]:127.0.0.1,127.0.0.2")
			Expect(err).ShouldNot(HaveOccurred())

			attributes1 := database.NewAttributeCollection([]*base.Attribute{
				attr1,
				attr2,
			}...)

			_, err = dataWriter.Write(ctx, "t1", database.NewTupleCollection(), attributes1)
			Expect(err).ShouldNot(HaveOccurred())

			attr3, err := attribute.Attribute("organization:organization-1$balance|integer:3000")
			Expect(err).ShouldNot(HaveOccurred())

			attributes2 := database.NewAttributeCollection([]*base.Attribute{
				attr3,
			}...)

			_, err = dataWriter.Write(ctx, "t1", database.NewTupleCollection(), attributes2)
			Expect(err).ShouldNot(HaveOccurred())

			it1, err := dataReader.QueryAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, "", database.NewCursorPagination())
			Expect(err).ShouldNot(HaveOccurred())

			Expect(it1.HasNext()).Should(Equal(true))
			Expect(it1.GetNext()).Should(Equal(attr3))
			Expect(it1.HasNext()).Should(Equal(true))
			Expect(it1.GetNext()).Should(Equal(attr2))
			Expect(it1.HasNext()).Should(Equal(false))
		})
	})

	Context("Read Attributes", func() {
		It("should write attributes and read attributes correctly", func() {
			ctx := context.Background()

			attr1, err := attribute.Attribute("organization:organization-1$public|boolean:true")
			Expect(err).ShouldNot(HaveOccurred())

			attr2, err := attribute.Attribute("organization:organization-2$ip_addresses|string[]:127.0.0.1,127.0.0.2")
			Expect(err).ShouldNot(HaveOccurred())

			attr3, err := attribute.Attribute("organization:organization-1$ip_addresses|string[]:127.0.0.1,127.0.0.2")
			Expect(err).ShouldNot(HaveOccurred())

			attr4, err := attribute.Attribute("organization:organization-1$balance|integer:3000")
			Expect(err).ShouldNot(HaveOccurred())

			attr5, err := attribute.Attribute("organization:organization-1$private|boolean:false")
			Expect(err).ShouldNot(HaveOccurred())

			attr6, err := attribute.Attribute("organization:organization-1$ppp|boolean[]:true,false")
			Expect(err).ShouldNot(HaveOccurred())

			attributes1 := database.NewAttributeCollection([]*base.Attribute{
				attr1,
				attr2,
				attr3,
				attr4,
				attr5,
				attr6,
			}...)

			token1, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(), attributes1)
			Expect(err).ShouldNot(HaveOccurred())

			col1, ct1, err := dataReader.ReadAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token1.String(), database.NewPagination(database.Size(2), database.Token("")))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col1.GetAttributes())).Should(Equal(2))

			col2, ct2, err := dataReader.ReadAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token1.String(), database.NewPagination(database.Size(3), database.Token(ct1.String())))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col2.GetAttributes())).Should(Equal(3))
			Expect(ct2.String()).Should(Equal(""))

			token3, err := dataWriter.Delete(ctx, "t1",
				&base.TupleFilter{},
				&base.AttributeFilter{
					Entity: &base.EntityFilter{
						Type: "organization",
						Ids:  []string{"organization-1"},
					},
					Attributes: []string{"ppp"},
				})
			Expect(err).ShouldNot(HaveOccurred())

			col3, ct3, err := dataReader.ReadAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
					Ids:  []string{"organization-1"},
				},
			}, token3.String(), database.NewPagination(database.Size(4), database.Token("")))
			Expect(err).ShouldNot(HaveOccurred())

			Expect(len(col3.GetAttributes())).Should(Equal(4))
			Expect(ct3.String()).Should(Equal(""))
		})
	})

	Context("Query Unique Subject References", func() {
		It("should write tuples and query unique subject references correctly", func() {
			ctx := context.Background()

			attr1, err := attribute.Attribute("organization:organization-1$public|boolean:true")
			Expect(err).ShouldNot(HaveOccurred())

			attr2, err := attribute.Attribute("organization:organization-2$ip_addresses|string[]:127.0.0.1,127.0.0.2")
			Expect(err).ShouldNot(HaveOccurred())

			tup1, err := tuple.Tuple("organization:organization-1#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup2, err := tuple.Tuple("organization:organization-3#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup3, err := tuple.Tuple("organization:organization-19#admin@user:user-2")
			Expect(err).ShouldNot(HaveOccurred())

			tup4, err := tuple.Tuple("organization:organization-10#admin@user:user-3")
			Expect(err).ShouldNot(HaveOccurred())

			tup5, err := tuple.Tuple("organization:organization-14#admin@organization:organization-8#member")
			Expect(err).ShouldNot(HaveOccurred())

			tup6, err := tuple.Tuple("repository:repository-13#admin@user:user-5")
			Expect(err).ShouldNot(HaveOccurred())

			attributes1 := database.NewAttributeCollection([]*base.Attribute{
				attr1,
				attr2,
			}...)

			tuples1 := database.NewTupleCollection([]*base.Tuple{
				tup1,
				tup2,
				tup3,
				tup4,
				tup5,
				tup6,
			}...)

			token1, err := dataWriter.Write(ctx, "t1", tuples1, attributes1)
			Expect(err).ShouldNot(HaveOccurred())

			refs1, _, err := dataReader.QueryUniqueSubjectReferences(ctx, "t1", &base.RelationReference{
				Type:     "user",
				Relation: "",
			}, []string{}, token1.String(), database.NewPagination())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(refs1)).Should(Equal(4))

			Expect(isSameArray(refs1, []string{"user-1", "user-2", "user-3", "user-5"})).Should(BeTrue())

			refs4, ct4, err := dataReader.QueryUniqueSubjectReferences(ctx, "t1", &base.RelationReference{
				Type:     "organization",
				Relation: "member",
			}, []string{}, token1.String(), database.NewPagination())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(refs4)).Should(Equal(1))
			Expect(ct4.String()).Should(Equal(""))

			Expect(isSameArray(refs4, []string{"organization-8"})).Should(BeTrue())
		})
	})

	Context("Error handling and edge cases", func() {
		It("should handle invalid cursor in QueryRelationships", func() {
			ctx := context.Background()

			// Test with invalid cursor
			_, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Cursor("invalid-cursor")))
			Expect(err).Should(HaveOccurred())
		})

		It("should handle different sorting options in QueryRelationships", func() {
			ctx := context.Background()

			tup1, err := tuple.Tuple("organization:org-a#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup2, err := tuple.Tuple("organization:org-b#admin@user:user-2")
			Expect(err).ShouldNot(HaveOccurred())

			tuples := database.NewTupleCollection([]*base.Tuple{
				tup1,
				tup2,
			}...)

			_, err = dataWriter.Write(ctx, "t1", tuples, database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			// Test entity_id sorting
			it1, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Sort("entity_id")))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(it1.HasNext()).Should(BeTrue())

			// Test subject_id sorting
			it2, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Sort("subject_id")))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(it2.HasNext()).Should(BeTrue())

			// Test invalid sorting (should not sort)
			it3, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Sort("invalid_sort")))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(it3.HasNext()).Should(BeTrue())
		})

		It("should handle limit in QueryRelationships", func() {
			ctx := context.Background()

			// Create multiple tuples
			var tuples []*base.Tuple
			for i := 1; i <= 5; i++ {
				tup, err := tuple.Tuple(fmt.Sprintf("organization:org-%d#admin@user:user-%d", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				tuples = append(tuples, tup)
			}

			_, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(tuples...), database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			// Test with limit
			it, err := dataReader.QueryRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Limit(3)))
			Expect(err).ShouldNot(HaveOccurred())

			count := 0
			for it.HasNext() {
				it.GetNext()
				count++
			}
			Expect(count).Should(Equal(3))
		})

		It("should handle invalid token in ReadRelationships", func() {
			ctx := context.Background()

			// Test with invalid token
			_, _, err := dataReader.ReadRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "invalid-token", database.NewPagination(database.Size(10), database.Token("invalid-token")))
			Expect(err).Should(HaveOccurred())
		})

		It("should handle different sorting options in QueryAttributes", func() {
			ctx := context.Background()

			attr1, err := attribute.Attribute("organization:org-a$public|boolean:true")
			Expect(err).ShouldNot(HaveOccurred())

			attr2, err := attribute.Attribute("organization:org-b$public|boolean:false")
			Expect(err).ShouldNot(HaveOccurred())

			attributes := database.NewAttributeCollection([]*base.Attribute{
				attr1,
				attr2,
			}...)

			_, err = dataWriter.Write(ctx, "t1", database.NewTupleCollection(), attributes)
			Expect(err).ShouldNot(HaveOccurred())

			// Test entity_id sorting
			it1, err := dataReader.QueryAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Sort("entity_id")))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(it1.HasNext()).Should(BeTrue())

			// Test invalid sorting (should not sort)
			it2, err := dataReader.QueryAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Sort("invalid_sort")))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(it2.HasNext()).Should(BeTrue())
		})

		It("should handle limit in QueryAttributes", func() {
			ctx := context.Background()

			// Create multiple attributes
			var attributes []*base.Attribute
			for i := 1; i <= 5; i++ {
				attr, err := attribute.Attribute(fmt.Sprintf("organization:org-%d$attr%d|boolean:true", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				attributes = append(attributes, attr)
			}

			_, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(), database.NewAttributeCollection(attributes...))
			Expect(err).ShouldNot(HaveOccurred())

			// Test with limit
			it, err := dataReader.QueryAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewCursorPagination(database.Limit(3)))
			Expect(err).ShouldNot(HaveOccurred())

			count := 0
			for it.HasNext() {
				it.GetNext()
				count++
			}
			Expect(count).Should(Equal(3))
		})

		It("should handle excluded subjects in QueryUniqueSubjectReferences", func() {
			ctx := context.Background()

			tup1, err := tuple.Tuple("organization:org-1#admin@user:user-1")
			Expect(err).ShouldNot(HaveOccurred())

			tup2, err := tuple.Tuple("organization:org-2#admin@user:user-2")
			Expect(err).ShouldNot(HaveOccurred())

			tup3, err := tuple.Tuple("organization:org-3#admin@user:user-3")
			Expect(err).ShouldNot(HaveOccurred())

			tuples := database.NewTupleCollection([]*base.Tuple{
				tup1,
				tup2,
				tup3,
			}...)

			_, err = dataWriter.Write(ctx, "t1", tuples, database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			// Test with excluded subjects
			refs, _, err := dataReader.QueryUniqueSubjectReferences(ctx, "t1", &base.RelationReference{
				Type:     "user",
				Relation: "",
			}, []string{"user-2"}, "", database.NewPagination())
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(refs)).Should(Equal(2))
			Expect(isSameArray(refs, []string{"user-1", "user-3"})).Should(BeTrue())
		})

		It("should handle pagination with page size in QueryUniqueSubjectReferences", func() {
			ctx := context.Background()

			// Create multiple tuples with different subjects
			var tuples []*base.Tuple
			for i := 1; i <= 10; i++ {
				tup, err := tuple.Tuple(fmt.Sprintf("organization:org-%d#admin@user:user-%d", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				tuples = append(tuples, tup)
			}

			_, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(tuples...), database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			// Test with page size
			refs, ct, err := dataReader.QueryUniqueSubjectReferences(ctx, "t1", &base.RelationReference{
				Type:     "user",
				Relation: "",
			}, []string{}, "", database.NewPagination(database.Size(3)))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(refs)).Should(Equal(3))
			Expect(ct.String()).ShouldNot(Equal(""))
		})

		It("should handle HeadSnapshot", func() {
			ctx := context.Background()

			snapshot, err := dataReader.HeadSnapshot(ctx, "t1")
			Expect(err).ShouldNot(HaveOccurred())
			Expect(snapshot).ShouldNot(BeNil())
		})

		It("should handle invalid token in ReadAttributes", func() {
			ctx := context.Background()

			// Test with invalid token
			_, _, err := dataReader.ReadAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "invalid-token", database.NewPagination(database.Size(10), database.Token("invalid-token")))
			Expect(err).Should(HaveOccurred())
		})

		It("should handle pagination with page size in ReadRelationships", func() {
			ctx := context.Background()

			// Create multiple tuples
			var tuples []*base.Tuple
			for i := 1; i <= 10; i++ {
				tup, err := tuple.Tuple(fmt.Sprintf("organization:org-%d#admin@user:user-%d", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				tuples = append(tuples, tup)
			}

			_, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(tuples...), database.NewAttributeCollection())
			Expect(err).ShouldNot(HaveOccurred())

			// Test with page size
			col, ct, err := dataReader.ReadRelationships(ctx, "t1", &base.TupleFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewPagination(database.Size(3)))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(col.GetTuples())).Should(Equal(3))
			Expect(ct.String()).ShouldNot(Equal(""))
		})

		It("should handle pagination with page size in ReadAttributes", func() {
			ctx := context.Background()

			// Create multiple attributes
			var attributes []*base.Attribute
			for i := 1; i <= 10; i++ {
				attr, err := attribute.Attribute(fmt.Sprintf("organization:org-%d$attr%d|boolean:true", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				attributes = append(attributes, attr)
			}

			_, err := dataWriter.Write(ctx, "t1", database.NewTupleCollection(), database.NewAttributeCollection(attributes...))
			Expect(err).ShouldNot(HaveOccurred())

			// Test with page size
			col, ct, err := dataReader.ReadAttributes(ctx, "t1", &base.AttributeFilter{
				Entity: &base.EntityFilter{
					Type: "organization",
				},
			}, "", database.NewPagination(database.Size(3)))
			Expect(err).ShouldNot(HaveOccurred())
			Expect(len(col.GetAttributes())).Should(Equal(3))
			Expect(ct.String()).ShouldNot(Equal(""))
		})
	})

	Context("Cancellation", func() {
		cancelled := base.ErrorCode_ERROR_CODE_CANCELLED.String()
		relationFilter := &base.TupleFilter{Entity: &base.EntityFilter{Type: "organization"}}
		attributeFilter := &base.AttributeFilter{Entity: &base.EntityFilter{Type: "organization"}}
		userReference := &base.RelationReference{Type: "user"}

		// Writes enough rows that every scan below runs more than one iteration.
		writeRows := func() {
			var tuples []*base.Tuple
			var attributes []*base.Attribute
			for i := 0; i < 5; i++ {
				tup, err := tuple.Tuple(fmt.Sprintf("organization:organization-%d#admin@user:user-%d", i, i))
				Expect(err).ShouldNot(HaveOccurred())
				tuples = append(tuples, tup)

				attr, err := attribute.Attribute(fmt.Sprintf("organization:organization-%d$public|boolean:true", i))
				Expect(err).ShouldNot(HaveOccurred())
				attributes = append(attributes, attr)
			}
			_, err := dataWriter.Write(context.Background(), "t1", database.NewTupleCollection(tuples...), database.NewAttributeCollection(attributes...))
			Expect(err).ShouldNot(HaveOccurred())
		}

		// Each read runs one reader method with the given context and returns its error.
		reads := map[string]func(ctx context.Context) error{
			"QueryRelationships": func(ctx context.Context) error {
				_, err := dataReader.QueryRelationships(ctx, "t1", relationFilter, "", database.NewCursorPagination())
				return err
			},
			"ReadRelationships": func(ctx context.Context) error {
				_, _, err := dataReader.ReadRelationships(ctx, "t1", relationFilter, "", database.NewPagination(database.Size(10), database.Token("")))
				return err
			},
			"QueryAttributes": func(ctx context.Context) error {
				_, err := dataReader.QueryAttributes(ctx, "t1", attributeFilter, "", database.NewCursorPagination())
				return err
			},
			"ReadAttributes": func(ctx context.Context) error {
				_, _, err := dataReader.ReadAttributes(ctx, "t1", attributeFilter, "", database.NewPagination(database.Size(10), database.Token("")))
				return err
			},
			"QueryUniqueSubjectReferences": func(ctx context.Context) error {
				_, _, err := dataReader.QueryUniqueSubjectReferences(ctx, "t1", userReference, []string{}, "", database.NewPagination(database.Size(10), database.Token("")))
				return err
			},
		}

		It("returns CANCELLED from every read when the context is already cancelled", func() {
			writeRows()
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			for name, read := range reads {
				Expect(read(ctx)).Should(MatchError(cancelled), name)
			}
			_, err := dataReader.QuerySingleAttribute(ctx, "t1", &base.AttributeFilter{
				Entity:     &base.EntityFilter{Type: "organization", Ids: []string{"organization-1"}},
				Attributes: []string{"public"},
			}, "")
			Expect(err).Should(MatchError(cancelled))
		})

		It("stops a scan when the context is cancelled part way through", func() {
			writeRows()
			for name, read := range reads {
				// Passes the check before the read and on the first row, then reports cancelled.
				ctx := &cancelAfterChecks{Context: context.Background()}
				ctx.remaining.Store(2)
				Expect(read(ctx)).Should(MatchError(cancelled), name)
			}
		})

		It("stops a scan cancelled while the filter is rejecting every row", func() {
			// These filters match no stored row, so the scan rejects every row and never reaches the
			// loop body. Cancellation must still be caught on the rejected-row advances, not missed
			// until the scan runs to the end and returns a clean empty result.
			writeRows()

			rejectAllTuples := &base.TupleFilter{
				Entity:  &base.EntityFilter{Type: "organization"},
				Subject: &base.SubjectFilter{Type: "user", Ids: []string{"nobody"}},
			}
			ctx := &cancelAfterChecks{Context: context.Background()}
			ctx.remaining.Store(3) // entry check, two rejected rows, then cancelled
			_, err := dataReader.QueryRelationships(ctx, "t1", rejectAllTuples, "", database.NewCursorPagination())
			Expect(err).Should(MatchError(cancelled))

			rejectAllAttrs := &base.AttributeFilter{
				Entity:     &base.EntityFilter{Type: "organization"},
				Attributes: []string{"nonexistent"},
			}
			ctx = &cancelAfterChecks{Context: context.Background()}
			ctx.remaining.Store(3)
			_, err = dataReader.QueryAttributes(ctx, "t1", rejectAllAttrs, "", database.NewCursorPagination())
			Expect(err).Should(MatchError(cancelled))
		})

		It("still reads normally with a live context", func() {
			writeRows()
			for name, read := range reads {
				Expect(read(context.Background())).Should(Succeed(), name)
			}
		})
	})
})

// cancelAfterChecks is a context that reports itself as live for a set number of Err calls and as
// cancelled after that, so a test can cancel a read part way through a scan without relying on timing.
type cancelAfterChecks struct {
	context.Context
	remaining atomic.Int64
}

func (c *cancelAfterChecks) Err() error {
	if c.remaining.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}
